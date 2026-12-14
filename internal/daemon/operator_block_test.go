package daemon

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// answersWhileHeld runs call while a backend stays blocked, and fails when the
// answer had to wait for it. It logs how long the caller waited.
func answersWhileHeld(t *testing.T, what string, release func(), call func() error) {
	t.Helper()
	started := time.Now()
	done := make(chan error, 1)
	go func() { done <- call() }()
	var err error
	select {
	case err = <-done:
	case <-time.After(scaled(1500 * time.Millisecond)):
		t.Errorf("%s waits for the blocked backend", what)
		release()
		err = <-done
	}
	t.Logf("%s answered after %d ms", what, time.Since(started).Milliseconds())
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

func TestWaitingDoesNotWaitForTheGateway(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	fa := &fakeAdapter{harness: "fake"}
	var armed atomic.Bool
	blocked := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(blocked) }) }
	n := startNode(t, g, nodeOpts{adapter: fa, cfg: func(c *Config) {
		c.testGatewayCall = func(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
			if typ == "session.upsert" && armed.Load() {
				<-blocked
			}
			return nil, false, nil
		}
	}})
	t.Cleanup(release) // before the node stops, which waits for the call
	busy := fakeSession("na", "alice")
	busy.Status = "busy"
	fa.setSessions(busy)
	eventually(t, "session", func() bool { return fa.host.SessionID("fake", "na") != "" })
	id := fa.host.SessionID("fake", "na")
	first, second := cliClient(t, n), cliClient(t, n)
	armed.Store(true)

	// Two parallel callers: the second one waited behind the first.
	var wg sync.WaitGroup
	for name, lc := range map[string]*localClient{"first waiting call": first, "second waiting call": second} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			answersWhileHeld(t, name, release, func() error {
				_, err := lc.call(protocol.MethodWaiting, map[string]any{"harness": "fake", "native_id": "na", "kind": "permission", "text": "Bash: git push"})
				return err
			})
		}()
	}
	wg.Wait()
	release()
	eventually(t, "the wait at the gateway", func() bool { return waitingOf(t, n, id) != nil })
}

func TestWaitingAndCompactionDoNotWaitForTheStore(t *testing.T) {
	t.Parallel()
	_, n, cli, nativeID := claudeCharterSession(t)
	claudePrompt(t, cli, nativeID, "first") // the row a compaction clears
	sid := n.adapter.host.SessionID("claude", nativeID)
	release := holdStore(t, n.d.st)

	other := cliClient(t, n)
	var wg sync.WaitGroup
	for name, call := range map[string]func() error{
		"compaction": func() error {
			_, err := cli.call(protocol.MethodCompaction, protocol.CompactionRequest{Harness: "claude", NativeID: nativeID})
			return err
		},
		"waiting": func() error {
			_, err := other.call(protocol.MethodWaiting, map[string]any{"harness": "claude", "native_id": nativeID, "kind": "permission", "text": "Bash: git push"})
			return err
		},
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			answersWhileHeld(t, name, release, call)
		}()
	}
	wg.Wait()

	release()
	eventually(t, "the stored block cleared", func() bool {
		var rows int
		return n.d.st.db.QueryRow(`SELECT count(*) FROM charter_sent WHERE session_id=?`, sid).Scan(&rows) == nil && rows == 0
	})
}

// Every workers answer takes the worker lock, so a cleanup pass that waits for
// a slow disk under that lock held up every operator read.
func TestWorkersDoesNotWaitForACleanupPass(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		pass func(d *Daemon, repo string)
	}{
		{"claim", func(d *Daemon, _ string) {
			d.cleanupClaim(cleanupWorktree{ID: "w_ended", Project: "shop", Path: "/nowhere", Branch: "agent-net/w_ended"}, true)
		}},
		{"legacy scan", func(d *Daemon, repo string) { d.observeLegacyWorktrees(context.Background(), repo, time.Now()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, w := lockTestDaemon(t)
			w.sessionID, w.taskText = "s_worker", "fix the cart"
			d.cfg.testGatewayCall = func(context.Context, string, any) (json.RawMessage, bool, error) {
				return json.RawMessage(`{"agents":[{"session_id":"s_worker","online":true,"worker":{"id":"w_slow"}}]}`), true, nil
			}
			repo := newRepo(t, "shop")
			release := holdStore(t, d.st)
			passed := make(chan struct{})
			go func() {
				defer close(passed)
				tc.pass(d, repo)
			}()
			eventually(t, "the cleanup to wait for the store", func() bool { return d.st.db.Stats().WaitCount > 0 })

			answersWhileHeld(t, "workers", release, func() error {
				res, err := d.workersView(context.Background(), protocol.WorkersQuery{})
				if err == nil && (len(res.Workers) != 1 || res.Workers[0].Task != "fix the cart") {
					t.Errorf("workers: %+v", res.Workers)
				}
				return err
			})
			release()
			<-passed
		})
	}
}

// The slow log says where the time went, so a slow call in the field can be
// traced to a lock, the gateway or the answer itself.
func TestSlowOperatorReadsNamePhases(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	fa := &fakeAdapter{harness: "fake"}
	logs := &logBuf{}
	var slow atomic.Bool
	n := startNode(t, g, nodeOpts{adapter: fa, logger: log.New(logs, "", 0), cfg: func(c *Config) {
		c.testGatewayCall = func(ctx context.Context, typ string, _ any) (json.RawMessage, bool, error) {
			if typ == "query.agents" && viaFrom(ctx) == protocol.ViaCLI && slow.Load() {
				time.Sleep(1100 * time.Millisecond) // past the operator call line
			}
			return nil, false, nil
		}
	}})
	fa.setSessions(fakeSession("na", "alice"))
	eventually(t, "session", func() bool { return fa.host.SessionID("fake", "na") != "" })
	cli := cliClient(t, n)

	slow.Store(true)
	cli.mustCall(protocol.OpWorkers, nil)
	for _, part := range [][]string{
		{"event=slow method=workers ", "gateway=1", "lock=", "build="},
		{`slow operator call "workers"`, "read=1"},
	} {
		if len(logs.lines(part...)) == 0 {
			t.Errorf("no line with %q in:\n%s", part, strings.Join(logs.lines("slow"), "\n"))
		}
	}

	// Neither call asks a backend any more, so a busy lock makes them slow.
	for method, params := range map[string]any{
		protocol.MethodWaiting:    map[string]any{"harness": "fake", "native_id": "na", "clear": true},
		protocol.MethodCompaction: protocol.CompactionRequest{Harness: "claude", NativeID: "unknown"},
	} {
		eventually(t, "a slow "+method+" line with its lock wait", func() bool {
			done := make(chan struct{})
			n.d.mu.Lock()
			go func() {
				defer close(done)
				cli.call(method, params)
			}()
			time.Sleep(300 * time.Millisecond)
			n.d.mu.Unlock()
			<-done
			return len(logs.lines("event=slow method="+method+" ", "lock=")) > 0
		})
	}
}
