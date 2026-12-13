package daemon

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/niparis/agent-net/internal/protocol"
)

// holdStore takes the store's one connection, so every read and write waits
// until release, as it does behind a slow disk.
func holdStore(t *testing.T, st *state) (release func()) {
	t.Helper()
	c, err := st.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	release = func() { once.Do(func() { c.Close() }) }
	t.Cleanup(release)
	return release
}

func lockTestDaemon(t *testing.T) (*Daemon, *worker) {
	t.Helper()
	st, err := openState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.close() })
	w := &worker{id: "w_slow", pid: os.Getpid(), ready: make(chan struct{})}
	d := &Daemon{st: st, log: log.New(io.Discard, "", 0), workers: map[string]*worker{w.id: w},
		cfg: Config{StateDir: t.TempDir()}}
	return d, w
}

// insideSessionReturns is the check every session_enter and TUI hello makes.
func insideSessionReturns(t *testing.T, d *Daemon, pid int) {
	t.Helper()
	inside := make(chan bool, 1)
	go func() { inside <- d.insideSession(pid) }()
	select {
	case ok := <-inside:
		if !ok {
			t.Fatal("the worker process is not inside a session")
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("insideSession waits for a worker write")
	}
}

func TestInsideSessionDoesNotBlockDuringWorkerSave(t *testing.T) {
	t.Parallel()
	d, w := lockTestDaemon(t)
	release := holdStore(t, d.st)
	saved := make(chan struct{})
	go func() {
		defer close(saved)
		d.keepWorkerActive(w, time.Now())
	}()
	eventually(t, "the save to wait for the store", func() bool { return d.st.db.Stats().WaitCount > 0 })
	insideSessionReturns(t, d, w.pid)
	release()
	<-saved
	rows, err := d.st.workers()
	if err != nil || len(rows) != 1 || rows[0].ID != w.id {
		t.Fatalf("the row was not saved: %+v %v", rows, err)
	}
}

func TestInsideSessionDoesNotBlockDuringWorkerEnd(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "FAKE:ignore", Isolation: protocol.IsolationNone})
	rec := readFake(t, repo)
	wk := w.d.workerBySession(res.SessionID)
	stopping := w.d.workerEnded(wk)
	release := holdStore(t, w.d.st)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		w.d.endWorker(wk, protocol.StopRequested)
	}()
	<-stopping
	insideSessionReturns(t, w.d, rec.Pid)
	release()
	<-ended
}

func TestWorkerLockIsFreeDuringCommitSessionWrite(t *testing.T) {
	t.Parallel()
	d, w := lockTestDaemon(t)
	w.worktree = t.TempDir()
	hooks, err := workerCommitHookPath(d.cfg.StateDir, w.id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(hooks, 0o700); err != nil {
		t.Fatal(err)
	}
	// A write to a pipe waits for a reader, like a write to a stalled disk.
	file := filepath.Join(hooks, "worker-session")
	if err := syscall.Mkfifo(file, 0o600); err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	go func() {
		defer close(ready)
		d.workerSessionReady(w, "s_slow")
	}()
	eventually(t, "a free worker lock during the write", func() bool {
		if !d.wmu.TryLock() {
			return false
		}
		defer d.wmu.Unlock()
		return w.sessionID == "s_slow"
	})
	got, err := os.ReadFile(file)
	if err != nil || string(got) != "s_slow" {
		t.Fatalf("commit session file: %q %v", got, err)
	}
	<-ready
}

func TestWriteOrderRunsWritesInTheOrderOfTheirPlaces(t *testing.T) {
	t.Parallel()
	var o writeOrder
	var got []string
	first := o.next(func() { got = append(got, "first") })
	second := o.next(func() { got = append(got, "second") })
	done := make(chan struct{})
	go func() {
		defer close(done)
		second()
	}()
	first()
	<-done
	if strings.Join(got, " ") != "first second" {
		t.Fatalf("writes ran as %v", got)
	}
}

func TestReadLoopDeliversResultsDuringSlowSettingsSync(t *testing.T) {
	t.Parallel()
	peer := &keepaliveGateway{accepted: make(chan *websocket.Conn, 4)}
	peer.respond.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(peer.serve))
	t.Cleanup(srv.Close)
	d := startLinkDaemon(t, srv.URL, 40*time.Millisecond, 80*time.Millisecond, 10*time.Second)
	ws := <-peer.accepted
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	release := holdStore(t, d.st)
	sync := `{"type":"settings.sync","revision":7,"values":[],"maturity":{}}`
	if err := ws.Write(ctx, websocket.MessageText, []byte(sync)); err != nil {
		t.Fatal(err)
	}
	// Later frames see the new settings before they are stored.
	eventually(t, "the new settings", func() bool { return d.SettingsSnapshot().Revision == 7 })
	if _, err := d.call(ctx, "query.projects", nil); err != nil {
		t.Fatalf("a pending call got no result: %v", err)
	}
	// The pong is sent from inside the daemon's read.
	if err := ws.Ping(ctx); err != nil {
		t.Fatalf("the daemon did not answer a ping: %v", err)
	}
	release()
	eventually(t, "the stored settings", func() bool {
		var rev int64
		return d.st.db.QueryRow(`SELECT revision FROM settings_snapshot WHERE id=1`).Scan(&rev) == nil && rev == 7
	})
}

func TestTUIListDoesNotWaitForNotificationStore(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi"})
	tui := dialLocal(t, n.sock)
	tui.mustCall("hello", map[string]any{"client": "cli", "tui": true})
	holdStore(t, n.d.st)
	listed := make(chan error, 1)
	go func() {
		_, err := tui.call("list", map[string]any{"include_owners": true})
		listed <- err
	}()
	select {
	case err := <-listed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the TUI list waits for the notification store")
	}
}

func TestOperatorReadCacheCoversSnapshotMethods(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		method, frame string
		params        map[string]any
	}{
		{"projects", "query.projects", nil},
		{"nodes", "query.nodes", nil},
		{protocol.OpWorkerProfiles, "worker.profile.list", nil},
		{protocol.OpChangesOwnerFind, protocol.FrameChangeList, nil},
		{"session_text", "query.session_text", map[string]any{"session_id": "s_elsewhere"}},
	} {
		t.Run(tc.method, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			calls := 0
			count := func() int { mu.Lock(); defer mu.Unlock(); return calls }
			release := make(chan struct{})
			g := startGateway(t, t.TempDir(), "")
			n := startNode(t, g, nodeOpts{cfg: func(c *Config) {
				c.testGatewayCall = func(ctx context.Context, typ string, _ any) (json.RawMessage, bool, error) {
					// The daemon reads some of these for itself too.
					if typ != tc.frame || viaFrom(ctx) != protocol.ViaCLI {
						return nil, false, nil
					}
					mu.Lock()
					calls++
					mu.Unlock()
					<-release
					return json.RawMessage(`{}`), true, nil
				}
			}})
			var once sync.Once
			open := func() { once.Do(func() { close(release) }) }
			t.Cleanup(open) // before the node stops, which waits for the call
			eventually(t, "the owner session", func() bool { return n.d.ownerSessionID() != "" })
			const readers = 3
			answers := make(chan error, readers)
			for range readers {
				cli := dialLocal(t, n.sock)
				cli.mustCall("hello", map[string]any{"client": "cli"})
				go func() {
					_, err := cli.call(tc.method, tc.params)
					answers <- err
				}()
			}
			eventually(t, "every read to share one call", func() bool {
				return operatorReaders(&n.d.operatorReads, tc.method) == readers
			})
			open()
			for range readers {
				if err := <-answers; err != nil {
					t.Fatal(err)
				}
			}
			if got := count(); got != 1 {
				t.Fatalf("concurrent reads made %d calls, want 1", got)
			}
			cli := dialLocal(t, n.sock)
			cli.mustCall("hello", map[string]any{"client": "cli"})
			cli.mustCall(tc.method, tc.params)
			if got := count(); got != 2 {
				t.Fatalf("a finished read was reused: %d calls", got)
			}
		})
	}
}

// operatorReaders counts the callers waiting on a shared read of method.
func operatorReaders(c *operatorReadCache, method string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	total := 0
	for key, e := range c.entries {
		if strings.HasPrefix(key, method+"\x00") {
			total += e.readers
		}
	}
	return total
}
