package daemon

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/niparis/agent-net/internal/protocol"
)

// A gateway that closes with "going away" is restarting. The daemon keeps
// dialing and is back right after the gateway listens again, however long its
// normal backoff is.
func TestLinkRedialsSoonAfterGatewayRestart(t *testing.T) {
	t.Parallel()
	peer := &keepaliveGateway{accepted: make(chan *websocket.Conn, 4)}
	peer.respond.Store(true)
	peer.traffic.Store(true)
	serveAt := func(addr string) *httptest.Server {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewUnstartedServer(http.HandlerFunc(peer.serve))
		srv.Listener.Close()
		srv.Listener = ln
		srv.Start()
		t.Cleanup(srv.Close)
		return srv
	}
	first := serveAt("127.0.0.1:0")
	startLinkDaemon(t, first.URL, 10*time.Second, 30*time.Second, time.Second)
	ws := <-peer.accepted
	addr := first.Listener.Addr().String()
	first.Close()
	ws.Close(websocket.StatusGoingAway, "gateway closing")
	// The gateway is down long enough for the first dials to be refused.
	time.Sleep(600 * time.Millisecond)
	serveAt(addr)
	listening := time.Now()
	select {
	case <-peer.accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("the daemon did not dial again")
	}
	took := time.Since(listening)
	t.Logf("dialed again %v after the gateway listened", took)
	if took > 500*time.Millisecond {
		t.Fatalf("dialed again %v after the gateway listened", took)
	}
}

// slowAdopter is a harness whose workers take long to take back.
type slowAdopter struct {
	claudeLauncher
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (a *slowAdopter) adopt(ctx context.Context, _ *Daemon, _ *worker) error {
	a.once.Do(func() { close(a.entered) })
	select {
	case <-a.release:
		return nil
	case <-ctx.Done():
		return errors.New("adoption timed out")
	}
}

// liveWorkerRow is the record of a worker whose process still runs.
func liveWorkerRow(t *testing.T, id string) workerRow {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	token, ok := procToken(cmd.Process.Pid)
	if !ok {
		t.Fatal("the worker process has no start token")
	}
	return workerRow{ID: id, Harness: "slow", Project: "test", SessionID: "s_" + id, PID: cmd.Process.Pid, PGID: cmd.Process.Pid,
		StartToken: token, StartedAt: time.Now(), LastActive: time.Now()}
}

// barrierAdopter is a harness whose workers wait until all of them are being
// taken back, so a serial adoption stalls at the first.
type barrierAdopter struct {
	claudeLauncher
	entered chan string
	release chan struct{}
}

func (a *barrierAdopter) adopt(ctx context.Context, _ *Daemon, w *worker) error {
	a.entered <- w.id
	select {
	case <-a.release:
		return nil
	case <-ctx.Done():
		return errors.New("adoption timed out")
	}
}

// The workers of the last run are taken back at the same time, so a restart
// waits for the slowest one, not for their sum.
func TestAdoptWorkersRunsConcurrently(t *testing.T) {
	t.Parallel()
	d, err := New(Config{
		NodeID: "n_test", Token: "test-token", Hostname: "test-host",
		StateDir: seededStateDir(t), SocketPath: shortDir(t) + "/d.sock",
		WorkerCache: t.TempDir(), WorkerTmp: t.TempDir(),
		ClaudeSessionsDir: t.TempDir(), PiSessionsDir: t.TempDir(),
		NoAutoUpgrade: true, DetectHarnesses: func(context.Context) []protocol.HarnessInfo { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.st.close() })
	adopter := &barrierAdopter{entered: make(chan string, 3), release: make(chan struct{})}
	d.launchers["barrier"] = adopter
	var rows []workerRow
	for _, id := range []string{"w_one", "w_two", "w_three"} {
		row := liveWorkerRow(t, id)
		row.Harness = "barrier"
		if err := d.st.saveWorker(row); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	d.noteWorkerProcesses()
	done := make(chan struct{})
	go func() {
		d.adoptWorkers()
		close(done)
	}()
	timeout := time.NewTimer(scaled(1500 * time.Millisecond))
	defer timeout.Stop()
	for i := range rows {
		select {
		case <-adopter.entered:
		case <-timeout.C:
			close(adopter.release)
			<-done
			t.Fatalf("only %d of %d workers were taken back at the same time: adoption runs one row at a time", i, len(rows))
		}
	}
	close(adopter.release)
	<-done
	d.wmu.Lock()
	workers, waiting := len(d.workers), len(d.unadopted)
	d.wmu.Unlock()
	if workers != len(rows) {
		t.Fatalf("%d workers adopted, want %d", workers, len(rows))
	}
	if waiting != 0 {
		t.Fatalf("%d worker processes still wait for adoption, want 0", waiting)
	}
}

// The socket answers while the workers of the last run are still being taken
// back. Until that ends, their processes still do not pass the owner gate, a
// call that needs them waits, and the gateway gets no link.
func TestSocketAnswersWhileWorkersAreAdopted(t *testing.T) {
	t.Parallel()
	peer := &keepaliveGateway{accepted: make(chan *websocket.Conn, 4)}
	peer.respond.Store(true)
	peer.traffic.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(peer.serve))
	t.Cleanup(srv.Close)
	sock := shortDir(t) + "/d.sock"
	d, err := New(Config{
		GatewayURL: srv.URL, NodeID: "n_test", Token: "test-token", Hostname: "test-host",
		StateDir: seededStateDir(t), SocketPath: sock,
		WorkerCache: t.TempDir(), WorkerTmp: t.TempDir(),
		ClaudeSessionsDir: t.TempDir(), PiSessionsDir: t.TempDir(),
		NoAutoUpgrade: true, DetectHarnesses: func(context.Context) []protocol.HarnessInfo { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	adopter := &slowAdopter{entered: make(chan struct{}), release: make(chan struct{})}
	d.launchers["slow"] = adopter
	rows := []workerRow{liveWorkerRow(t, "w_one"), liveWorkerRow(t, "w_two")}
	for _, row := range rows {
		if err := d.st.saveWorker(row); err != nil {
			t.Fatal(err)
		}
	}
	started := make(chan error, 1)
	began := time.Now()
	go func() { started <- d.Start(context.Background()) }()
	release := sync.OnceFunc(func() { close(adopter.release) })
	t.Cleanup(func() {
		release()
		<-d.adopted
		d.Stop()
	})
	<-adopter.entered

	cli := dialLocal(t, sock)
	if _, err := cli.callWithin(scaled(5*time.Second), "hello", map[string]any{"client": "cli", "protocol": protocol.LocalProtocol}); err != nil {
		t.Fatalf("hello during adoption: %v", err)
	}
	waiting := make(chan struct{})
	go func() {
		cli.call(protocol.OpWorkers, nil)
		close(waiting)
	}()
	if _, err := cli.callWithin(scaled(5*time.Second), "info", nil); err != nil {
		t.Fatalf("info during adoption: %v", err)
	}
	t.Logf("the socket answered %v after the start began", time.Since(began))
	for _, row := range rows {
		if !d.insideSession(row.PID) {
			t.Errorf("worker %s passes the owner gate during adoption", row.ID)
		}
	}
	select {
	case <-waiting:
		t.Error("a call that needs the workers was answered during adoption")
	default:
	}
	if len(peer.accepted) != 0 {
		t.Error("the gateway link started before adoption finished")
	}

	release()
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	<-waiting
	if got := d.workerCount(); got != 2 {
		t.Fatalf("%d workers adopted, want 2", got)
	}
	select {
	case <-peer.accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("no gateway link after adoption")
	}
}
