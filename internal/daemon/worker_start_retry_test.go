package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// gatewayHook wraps chosen frames of the daemon's gateway link. fn returns
// handled=true to answer the frame itself; false passes it on to the gateway.
func gatewayHook(typ string, fn func(ctx context.Context, n int32) (json.RawMessage, bool, error), calls *atomic.Int32) func(*Config) {
	return func(c *Config) {
		c.testGatewayCall = func(ctx context.Context, t string, params any) (json.RawMessage, bool, error) {
			if t != typ {
				return nil, false, nil
			}
			return fn(ctx, calls.Add(1))
		}
	}
}

// noOpenStarts waits until the gateway has no start left open.
func noOpenStarts(t *testing.T, g *testGateway) {
	t.Helper()
	eventually(t, "no start left open at the gateway", func() bool {
		n, err := g.gw.Store().OpenStarts()
		return err == nil && n == 0
	})
}

func startThroughGateway(t *testing.T, w *workerNode, pi *localClient) protocol.WorkerStartResult {
	t.Helper()
	r := startFrom(t, pi, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "do work", Isolation: protocol.IsolationWorktree})
	if r.SessionID == "" {
		t.Fatalf("start: %+v", r)
	}
	return r
}

// taskCount counts the initial briefs a worker session got from its owner.
func taskCount(t *testing.T, w *workerNode, session, owner string) int {
	t.Helper()
	// The gateway does not know the session until the worker registers.
	raw, err := w.cli.call("messages", protocol.QueryMessages{SessionID: session, Limit: 50})
	if err != nil {
		return 0
	}
	var r struct {
		Messages []protocol.Message `json:"messages"`
	}
	json.Unmarshal(raw, &r)
	n := 0
	for _, m := range r.Messages {
		if m.To == session && m.From == owner && protocol.IsWorkerTask(m) {
			n++
		}
	}
	return n
}

func hasTask(t *testing.T, w *workerNode, session, owner string) bool {
	t.Helper()
	return taskCount(t, w, session, owner) > 0
}

func notStartedNotices(t *testing.T, w *workerNode, owner string) []protocol.Message {
	t.Helper()
	var out []protocol.Message
	for _, m := range w.messagesOf(t, owner) {
		if strings.Contains(m.Body, "status: not started") {
			out = append(out, m)
		}
	}
	return out
}

// One task-send call waits longer than the 20 s of the link: the gateway
// relays it to the owner's machine. A gateway that answers late does not end a
// running worker.
func TestQueuedStartTaskSendHasALongCallWait(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	var calls atomic.Int32
	var wait atomic.Int64
	w := startWorkerNode(t, g, shortSet, gatewayHook("worker.queued_start", func(ctx context.Context, n int32) (json.RawMessage, bool, error) {
		wait.Store(int64(callWait(ctx)))
		time.Sleep(1500 * time.Millisecond) // a slow gateway
		return nil, false, nil
	}, &calls))
	repo := newRepo(t, "shop")
	w.register(t, repo)
	pi, owner := helloPi(t, w.node, "owner", repo, true)
	r := startThroughGateway(t, w, pi)
	eventually(t, "the worker has its task", func() bool { return hasTask(t, w, r.SessionID, owner) })
	if d := time.Duration(wait.Load()); d <= 20*time.Second || d < queuedStartWait {
		t.Errorf("the call waits %v, want at least %v", d, queuedStartWait)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("worker.queued_start calls = %d, want 1", n)
	}
	if ns := notStartedNotices(t, w, owner); len(ns) != 0 {
		t.Errorf("a not-started notice for a worker that started:\n%s", ns[0].Body)
	}
	if w.d.workerBySession(r.SessionID) == nil {
		t.Error("the worker was stopped")
	}
	noOpenStarts(t, g)
}

// A gateway that stalls past the wait of one call and then recovers still gets
// the task to the same worker. A call that got no answer is not a failure: the
// worker keeps running, and the next call delivers its task once.
func TestQueuedStartTaskSendRetriesAfterAGatewayStall(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	var calls atomic.Int32
	stalled := gatewayHook("worker.queued_start", func(ctx context.Context, n int32) (json.RawMessage, bool, error) {
		if n > 1 {
			return nil, false, nil
		}
		select {
		case <-time.After(callWait(ctx)):
			return nil, true, errGatewayTimeout
		case <-ctx.Done():
			return nil, true, ctx.Err()
		}
	}, &calls)
	w := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.testQueuedTaskTimeout = 300 * time.Millisecond
		stalled(c)
	})
	repo := newRepo(t, "shop")
	w.register(t, repo)
	pi, owner := helloPi(t, w.node, "owner", repo, true)
	r := startThroughGateway(t, w, pi)
	eventually(t, "the worker has its task after the gateway recovers", func() bool {
		return taskCount(t, w, r.SessionID, owner) == 1
	})
	if n := calls.Load(); n < 2 {
		t.Errorf("worker.queued_start calls = %d, want a retry after the stall", n)
	}
	if w.d.workerBySession(r.SessionID) == nil {
		t.Error("the worker was ended by a gateway that only stalled")
	}
	if ns := notStartedNotices(t, w, owner); len(ns) != 0 {
		t.Errorf("a not-started notice for a worker that got its task:\n%s", ns[0].Body)
	}
	noOpenStarts(t, g)
}

// Another call for the same start may still be in flight, so the gateway
// answers "start is not open". That is not a refusal: the send tries again,
// and the task reaches the worker once. (The gateway proves that a repeated
// call for a start whose task landed relays no second task.)
func TestQueuedStartTaskSendRetriesWhileTheStartIsInFlight(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	var calls atomic.Int32
	inFlight := gatewayHook("worker.queued_start", func(ctx context.Context, n int32) (json.RawMessage, bool, error) {
		if n <= 2 {
			return nil, true, retryableRemote{RemoteError("start q_1 is not open")}
		}
		return nil, false, nil
	}, &calls)
	w := startWorkerNode(t, g, shortSet, inFlight)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	pi, owner := helloPi(t, w.node, "owner", repo, true)
	r := startThroughGateway(t, w, pi)
	eventually(t, "the worker has its task once the first call is done", func() bool {
		return calls.Load() == 3 && taskCount(t, w, r.SessionID, owner) == 1
	})
	if n := calls.Load(); n != 3 {
		t.Errorf("worker.queued_start calls = %d, want 3 (two while the first was in flight, one that landed)", n)
	}
	if w.d.workerBySession(r.SessionID) == nil {
		t.Error("the worker was ended by a start that was only in flight")
	}
	if ns := notStartedNotices(t, w, owner); len(ns) != 0 {
		t.Errorf("a not-started notice for a worker that got its task:\n%s", ns[0].Body)
	}
	noOpenStarts(t, g)
}

// A relay repeated for the same start stores the task once: its idempotency
// key comes from the start reference, so the gateway drops the repeat.
func TestQueuedTaskRelayedTwiceIsStoredOnce(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	pi, owner := helloPi(t, w.node, "owner", repo, true)
	r := startThroughGateway(t, w, pi)
	eventually(t, "the worker has its task", func() bool { return taskCount(t, w, r.SessionID, owner) == 1 })
	wk := w.d.workerBySession(r.SessionID)
	if wk == nil {
		t.Fatal("the worker is not running")
	}
	w.d.wmu.Lock()
	ref := wk.startRef
	w.d.wmu.Unlock()
	p := protocol.WorkerQueuedStart{Ref: ref, Owner: owner, SessionID: r.SessionID, Harness: "opencode", Project: "shop", Task: "do work"}
	for i := 0; i < 2; i++ {
		if err := w.d.sendQueuedTask(t.Context(), p); err != nil {
			t.Fatalf("relay %d: %v", i+1, err)
		}
	}
	if n := taskCount(t, w, r.SessionID, owner); n != 1 {
		t.Errorf("the worker got %d tasks, want 1", n)
	}
}

// A real refusal ends the start: one call, one notice, a start_failed record.
// A timeout is not a refusal and is retried instead (see the stall test).
func TestQueuedStartTaskSendFailureEndsTheStart(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"refusal", RemoteError("session is not a worker of this node with that owner"), "not a worker of this node"},
		{"start not open", RemoteError("start q_1 is not open"), "is not open"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := startGateway(t, t.TempDir(), "")
			var calls atomic.Int32
			w := startWorkerNode(t, g, shortSet, gatewayHook("worker.queued_start", func(ctx context.Context, n int32) (json.RawMessage, bool, error) {
				return nil, true, tc.err
			}, &calls))
			repo := newRepo(t, "shop")
			w.register(t, repo)
			pi, owner := helloPi(t, w.node, "owner", repo, true)
			r := startThroughGateway(t, w, pi)
			eventually(t, "one not-started notice", func() bool {
				ns := notStartedNotices(t, w, owner)
				return len(ns) == 1 && strings.Contains(ns[0].Body, "its task could not be sent") && strings.Contains(ns[0].Body, tc.want)
			})
			if n := calls.Load(); n != 1 {
				t.Errorf("worker.queued_start calls = %d, want 1", n)
			}
			noOpenStarts(t, g)
			eventually(t, "a start_failed record", func() bool {
				rows, _ := w.d.st.workers()
				for _, row := range rows {
					if row.SessionID == r.SessionID && row.EndedReason == protocol.StopStartFails {
						return true
					}
				}
				return false
			})
		})
	}
}

// The task send belongs to the worker: when the worker is stopped, the call is
// cancelled and the start is ended.
func TestQueuedStartTaskSendStopsWhenTheWorkerEnds(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	var calls atomic.Int32
	cancelled := make(chan struct{})
	w := startWorkerNode(t, g, shortSet, gatewayHook("worker.queued_start", func(ctx context.Context, n int32) (json.RawMessage, bool, error) {
		<-ctx.Done()
		close(cancelled)
		return nil, true, ctx.Err()
	}, &calls))
	repo := newRepo(t, "shop")
	w.register(t, repo)
	pi, owner := helloPi(t, w.node, "owner", repo, true)
	r := startThroughGateway(t, w, pi)
	eventually(t, "the task send is waiting", func() bool { return calls.Load() == 1 })
	wk := w.d.workerBySession(r.SessionID)
	if wk == nil {
		t.Fatal("no worker")
	}
	w.d.endWorker(wk, protocol.StopRequested)
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("the task send went on after the worker ended")
	}
	// The worker never got its task, and the gateway must not keep the start
	// open: the owner hears once that it did not start.
	eventually(t, "one not-started notice", func() bool {
		ns := notStartedNotices(t, w, owner)
		return len(ns) == 1 && strings.Contains(ns[0].Body, "ended before its task was sent")
	})
	noOpenStarts(t, g)
}

// The not-started report is tried again while the gateway does not answer, and
// not again after a refusal.
func TestNotStartedReportIsRetried(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	var sendCalls, reports atomic.Int32
	hook := gatewayHook("worker.queued_start", func(ctx context.Context, n int32) (json.RawMessage, bool, error) {
		return nil, true, RemoteError("refused")
	}, &sendCalls)
	report := gatewayHook("worker.not_started", func(ctx context.Context, n int32) (json.RawMessage, bool, error) {
		if n <= 2 {
			return nil, true, errGatewayTimeout
		}
		return nil, false, nil
	}, &reports)
	both := func(c *Config) {
		hook(c)
		first := c.testGatewayCall
		report(c)
		second := c.testGatewayCall
		c.testGatewayCall = func(ctx context.Context, typ string, params any) (json.RawMessage, bool, error) {
			if typ == "worker.queued_start" {
				return first(ctx, typ, params)
			}
			return second(ctx, typ, params)
		}
	}
	w := startWorkerNode(t, g, shortSet, both)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	pi, owner := helloPi(t, w.node, "owner", repo, true)
	startThroughGateway(t, w, pi)
	eventually(t, "the notice after two failed reports", func() bool { return len(notStartedNotices(t, w, owner)) == 1 })
	if n := reports.Load(); n != 3 {
		t.Errorf("worker.not_started calls = %d, want 3", n)
	}
}

// A launch the machine refuses is ended at once: the caller got the refusal,
// and the gateway keeps no start open.
func TestRefusedLaunchLeavesNoStartOpen(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	pi, _ := helloPi(t, w.node, "caller", repo, true)
	// The machine refuses a task that, with the project rules, does not fit in
	// one message. The gateway and the caller's own check pass it: they do not
	// see the rules.
	if err := os.MkdirAll(filepath.Join(repo, ".agent-net"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent-net", "worker.md"), []byte(strings.Repeat("rule\n", 3000)), 0o644); err != nil {
		t.Fatal(err)
	}
	task := strings.Repeat("x", protocol.MaxBodyBytes-len(protocol.WorkerTaskBodyBriefBar("", protocol.WorkerBrief{Notes: ""}, "/x", "b", "", "", "", "", "", settings.Snapshot{}, "", nil))-100)
	_, err := pi.call("worker_start", protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: task, Isolation: protocol.IsolationNone})
	if err == nil {
		t.Fatal("the launch was not refused")
	}
	// It was the machine that refused, after the gateway tracked the start.
	if len(w.logs.lines("worker.refused")) == 0 {
		t.Fatalf("the machine did not refuse the launch: %v", err)
	}
	noOpenStarts(t, g)
}

// A gateway storage error on the report reaches the daemon over the real link
// marked as the gateway's own fault, and the report is tried again until it
// is stored. A refusal is not tried again (TestQueuedStartTaskSendFailureEndsTheStart).
func TestNotStartedReportRetriesAGatewayStorageError(t *testing.T) {
	dir := t.TempDir()
	g := startGateway(t, dir, "")
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "gateway.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	var sendCalls, reports atomic.Int32
	refuse := gatewayHook("worker.queued_start", func(ctx context.Context, n int32) (json.RawMessage, bool, error) {
		return nil, true, RemoteError("refused")
	}, &sendCalls)
	count := gatewayHook("worker.not_started", func(ctx context.Context, n int32) (json.RawMessage, bool, error) {
		if n == 3 { // the storage works again
			if _, err := db.Exec(`DROP TRIGGER fail_notice`); err != nil {
				t.Error(err)
			}
		}
		return nil, false, nil
	}, &reports)
	w := startWorkerNode(t, g, shortSet, func(c *Config) {
		refuse(c)
		first := c.testGatewayCall
		count(c)
		second := c.testGatewayCall
		c.testGatewayCall = func(ctx context.Context, typ string, params any) (json.RawMessage, bool, error) {
			if typ == "worker.queued_start" {
				return first(ctx, typ, params)
			}
			return second(ctx, typ, params)
		}
	})
	if _, err := db.Exec(`CREATE TRIGGER fail_notice BEFORE INSERT ON messages WHEN NEW.sender='agent-net'
		BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	repo := newRepo(t, "shop")
	w.register(t, repo)
	pi, owner := helloPi(t, w.node, "owner", repo, true)
	startThroughGateway(t, w, pi)
	eventually(t, "the notice once the storage works", func() bool { return len(notStartedNotices(t, w, owner)) == 1 })
	if n := reports.Load(); n != 3 {
		t.Errorf("worker.not_started calls = %d, want 3 (two storage errors, one success)", n)
	}
	noOpenStarts(t, g)
}

// The gateway link drops between the launch and the task send, as a gateway
// restart does. The task send waits for the link, and the worker gets its task
// once the link is back, exactly once.
func TestQueuedStartTaskSendWaitsForTheLinkToReturn(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	var calls atomic.Int32
	w := startWorkerNode(t, g, shortSet, gatewayHook("worker.queued_start", func(ctx context.Context, n int32) (json.RawMessage, bool, error) {
		if n == 1 {
			// The link is down for the first try, as it is for a few seconds
			// after a gateway restart.
			return nil, true, errNotConnected
		}
		return nil, false, nil
	}, &calls))
	repo := newRepo(t, "shop")
	w.register(t, repo)
	pi, owner := helloPi(t, w.node, "owner", repo, true)
	r := startThroughGateway(t, w, pi)
	eventually(t, "the worker has its task once the link is back", func() bool { return taskCount(t, w, r.SessionID, owner) == 1 })
	if n := calls.Load(); n != 2 {
		t.Errorf("worker.queued_start calls = %d, want 2 (one while the link was down, one after it returned)", n)
	}
	if w.d.workerBySession(r.SessionID) == nil {
		t.Error("the worker was stopped for a link that came back")
	}
	if ns := notStartedNotices(t, w, owner); len(ns) != 0 {
		t.Errorf("a not-started notice for a worker that got its task:\n%s", ns[0].Body)
	}
	noOpenStarts(t, g)
}

// A link that stays down does not end a worker that is running: the task send
// keeps trying, the way it waits for a link that comes back.
func TestQueuedStartTaskSendKeepsTheWorkerWhileTheLinkIsDown(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	var calls atomic.Int32
	down := gatewayHook("worker.queued_start", func(ctx context.Context, n int32) (json.RawMessage, bool, error) {
		return nil, true, errNotConnected
	}, &calls)
	w := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.testQueuedTaskTimeout = 200 * time.Millisecond
		down(c)
	})
	repo := newRepo(t, "shop")
	w.register(t, repo)
	pi, owner := helloPi(t, w.node, "owner", repo, true)
	r := startThroughGateway(t, w, pi)
	eventually(t, "the task send tries again while the link is down", func() bool { return calls.Load() >= 3 })
	if w.d.workerBySession(r.SessionID) == nil {
		t.Error("the worker was ended for a link that is down")
	}
	if ns := notStartedNotices(t, w, owner); len(ns) != 0 {
		t.Errorf("a not-started notice while the task send still waits for the link:\n%s", ns[0].Body)
	}
}

// A worker whose task never comes is ended by the idle limit the machine
// already has, and its caller hears that it did not start.
func TestQueuedStartTaskSendEndsByTheIdleLimitWhenTheTaskNeverComes(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	var calls atomic.Int32
	down := gatewayHook("worker.queued_start", func(ctx context.Context, n int32) (json.RawMessage, bool, error) {
		return nil, true, errNotConnected
	}, &calls)
	set := shortSet
	set.Idle = 400 * time.Millisecond
	set.StartTimeout = 200 * time.Millisecond
	w := startWorkerNode(t, g, set, func(c *Config) {
		c.testQueuedTaskTimeout = 200 * time.Millisecond
		down(c)
	})
	repo := newRepo(t, "shop")
	w.register(t, repo)
	pi, owner := helloPi(t, w.node, "owner", repo, true)
	r := startThroughGateway(t, w, pi)
	eventually(t, "the task send waits for the link", func() bool { return calls.Load() >= 1 })
	if w.d.workerBySession(r.SessionID) == nil {
		t.Fatal("the worker is not running")
	}
	// The task never comes, and the machine's own idle clock runs out.
	w.d.wmu.Lock()
	for _, wk := range w.d.workers {
		if wk.sessionID == r.SessionID {
			wk.lastActive = time.Now().Add(-time.Hour)
		}
	}
	w.d.wmu.Unlock()
	eventually(t, "the worker ends as idle", func() bool { return w.d.workerBySession(r.SessionID) == nil })
	eventually(t, "one not-started notice", func() bool {
		ns := notStartedNotices(t, w, owner)
		return len(ns) == 1 && strings.Contains(ns[0].Body, "ended before its task was sent")
	})
	eventually(t, "the worker row ends as idle", func() bool {
		rows, _ := w.d.st.workers()
		for _, row := range rows {
			if row.SessionID == r.SessionID && row.EndedReason == protocol.StopIdle {
				return true
			}
		}
		return false
	})
	noOpenStarts(t, g)
}

type workerStartLinkRecovery struct {
	g      *testGateway
	w      *workerNode
	owner  string
	result protocol.WorkerStartResult
}

func beginWorkerStartWhileGatewayRestarts(t *testing.T, linkWait time.Duration) workerStartLinkRecovery {
	t.Helper()
	g := startGateway(t, t.TempDir(), "")
	judgeStarted := make(chan struct{})
	releaseJudge := make(chan struct{})
	startAttempt := make(chan struct{}, 4)
	w := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.testStartBudget = 50 * time.Millisecond
		c.testWorkerStartLinkWait = linkWait
		c.testAssess = func(ctx context.Context, project, task string) *protocol.WorkerAssessment {
			close(judgeStarted)
			select {
			case <-releaseJudge:
			case <-ctx.Done():
			}
			return &protocol.WorkerAssessment{RunID: protocol.NewID("k"), Label: "normal", PickerLabel: "normal", AssessedAt: time.Now().Unix()}
		}
		c.testGatewayCall = func(ctx context.Context, typ string, params any) (json.RawMessage, bool, error) {
			if typ == "worker.start" {
				select {
				case startAttempt <- struct{}{}:
				default:
				}
			}
			return nil, false, nil
		}
	})
	repo := newRepo(t, "shop")
	w.register(t, repo)
	pi, owner := helloPi(t, w.node, "owner", repo, true)
	res := startFrom(t, pi, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1", Task: "do work", Isolation: protocol.IsolationWorktree})
	if res.Status != "accepted" || res.StartID == "" {
		t.Fatalf("answer %+v", res)
	}
	t.Logf("step: open worker start; frame: accepted start %s, no worker session yet", res.StartID)
	select {
	case <-judgeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("the difficulty judge did not start")
	}
	g.stop()
	eventually(t, "gateway link down", func() bool { return !w.d.Connected() })
	t.Log("step: restart gateway during judge; frame: gateway link disconnected")
	close(releaseJudge)
	select {
	case <-startAttempt:
	case <-time.After(2 * time.Second):
		t.Fatal("worker.start did not reach the disconnected gateway")
	}
	t.Log("step: finish judge; frame: worker.start reached the daemon while the link was down")
	return workerStartLinkRecovery{g: g, w: w, owner: owner, result: res}
}

func TestAcceptedWorkerStartRetriesWhenGatewayReconnects(t *testing.T) {
	r := beginWorkerStartWhileGatewayRestarts(t, time.Second)
	g := startGatewayWith(t, r.g.dir, r.g.addr, 0, nil)
	eventually(t, "the worker start reaches the caller", func() bool {
		return len(r.w.logs.lines("worker.started")) == 1 && r.w.d.Connected()
	})
	if r.w.d.workerCount() != 1 {
		t.Fatalf("worker count = %d, want 1", r.w.d.workerCount())
	}
	r.w.d.wmu.Lock()
	var session string
	for _, worker := range r.w.d.workers {
		session = worker.sessionID
		break
	}
	r.w.d.wmu.Unlock()
	eventually(t, "the task reaches the worker once", func() bool { return taskCount(t, r.w, session, r.owner) == 1 })
	if ns := notStartedNotices(t, r.w, r.owner); len(ns) != 0 {
		t.Fatalf("not-started notice for a recovered start: %s", ns[0].Body)
	}
	t.Logf("step: reconnect gateway; frame: worker session %s received the task once, caller has no not-started notice", session)
	noOpenStarts(t, g)
}

func TestAcceptedWorkerStartReportsWhenGatewayStaysDown(t *testing.T) {
	r := beginWorkerStartWhileGatewayRestarts(t, 250*time.Millisecond)
	eventually(t, "the bounded worker.start retry expires", func() bool {
		return len(r.w.logs.lines("worker.not_started", "start="+r.result.StartID)) == 1
	})
	g := startGatewayWith(t, r.g.dir, r.g.addr, 0, nil)
	eventually(t, "the not-started notice reaches the caller", func() bool {
		if !r.w.d.Connected() {
			return false
		}
		for _, m := range notStartedNotices(t, r.w, r.owner) {
			if strings.Contains(m.Body, "start: "+r.result.StartID) {
				return true
			}
		}
		return false
	})
	notices := notStartedNotices(t, r.w, r.owner)
	for _, notice := range notices {
		if strings.Contains(notice.Body, "start: "+r.result.StartID) {
			t.Logf("step: reconnect after retry bound; frame: caller inbox notice %q", notice.Body)
			break
		}
	}
	if r.w.d.workerCount() != 0 {
		t.Fatalf("worker count = %d, want 0", r.w.d.workerCount())
	}
	noOpenStarts(t, g)
}

// The worker process ends while the task send waits for the link. The start
// ends as not started, with the reason that the worker ended.
func TestQueuedStartTaskSendStopsWaitingWhenTheWorkerEnds(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	var calls atomic.Int32
	down := gatewayHook("worker.queued_start", func(ctx context.Context, n int32) (json.RawMessage, bool, error) {
		return nil, true, errNotConnected
	}, &calls)
	w := startWorkerNode(t, g, shortSet, down)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	pi, owner := helloPi(t, w.node, "owner", repo, true)
	r := startThroughGateway(t, w, pi)
	eventually(t, "the task send waits for the link", func() bool {
		return len(w.logs.lines("worker.started")) == 1 && calls.Load() >= 1
	})
	wk := w.d.workerBySession(r.SessionID)
	if wk == nil {
		t.Fatal("the worker is not running")
	}
	w.d.wmu.Lock()
	pid := wk.pid
	w.d.wmu.Unlock()
	// The harness process crashes while the link is down.
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	eventually(t, "one not-started notice", func() bool {
		ns := notStartedNotices(t, w, owner)
		return len(ns) == 1 && strings.Contains(ns[0].Body, "ended before its task was sent")
	})
	eventually(t, "the worker process is gone", func() bool { return !alive(pid) })
	noOpenStarts(t, g)
}
