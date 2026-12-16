package gateway

import (
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// workerOf makes a worker session on node A, owned by session b.
func workerOf(t *testing.T, f *startsFixture) string {
	t.Helper()
	worker, err := f.s.UpsertSession(f.nodeA, protocol.SessionInfo{Harness: "codex", NativeID: "w1", Name: "w1",
		Worker: &protocol.WorkerInfo{ID: "w_1", Owner: f.b}})
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

// trackBoundStart tracks a start of node A, owned by session b, and binds it to
// the worker session its launch named.
func trackBoundStart(t *testing.T, f *startsFixture, ref, worker string) {
	t.Helper()
	if err := f.s.trackWorkerStart(ref, f.nodeA, f.b, "shop", "codex", ""); err != nil {
		t.Fatal(err)
	}
	if err := f.s.startSession(f.nodeA, ref, worker); err != nil {
		t.Fatal(err)
	}
}

// endWorker records the end of a worker's run, as its machine reports it.
func endWorker(t *testing.T, f *startsFixture, worker string) {
	t.Helper()
	if err := f.s.RecordWorkerRun(protocol.WorkerRun{NodeID: f.nodeA, SessionID: worker, Harness: "codex",
		Outcome: protocol.OutcomeStopped, EndedAt: f.clock.now().Unix()}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.SetWorkerSessionEnded(f.nodeA, worker); err != nil {
		t.Fatal(err)
	}
}

func startStateOf(t *testing.T, f *startsFixture, ref string) (state, reason string) {
	t.Helper()
	if err := f.s.db.QueryRow(`SELECT state, reason FROM worker_starts WHERE ref=?`, ref).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	return state, reason
}

// startingRefs lists the refs that agent_workers_find shows as starting.
func startingRefs(t *testing.T, f *startsFixture) []string {
	t.Helper()
	starts, err := f.g.workers().PendingStarts()
	if err != nil {
		t.Fatal(err)
	}
	var refs []string
	for _, p := range starts {
		if p.State == protocol.StartStarting {
			refs = append(refs, p.ID)
		}
	}
	return refs
}

// A machine that died mid-launch never reports its start. Once the worker of
// the start has ended, the gateway ends the start as not started, with why.
func TestStartWhoseWorkerEndedIsEnded(t *testing.T) {
	t.Parallel()
	f := newStartsFixture(t)
	worker := workerOf(t, f)
	trackBoundStart(t, f, "q_ended", worker)
	f.clock.advance(time.Minute)
	endWorker(t, f, worker)

	if _, err := f.s.ExpireStarts(0); err != nil {
		t.Fatal(err)
	}
	if state, reason := startStateOf(t, f, "q_ended"); state != "not_started" || reason == "" {
		t.Errorf("start of an ended worker: state %q reason %q, want not_started with a reason", state, reason)
	}
	if refs := startingRefs(t, f); len(refs) != 0 {
		t.Errorf("an ended start is still listed as starting: %v", refs)
	}
}

// A launch whose worker went offline and stayed offline is ended once it is past
// the limit: its machine is gone, and no live worker waits for the task.
func TestOpenStartPastTheLimitIsEnded(t *testing.T) {
	t.Parallel()
	f := newStartsFixture(t)
	worker := workerOf(t, f)
	trackBoundStart(t, f, "q_stale", worker)
	if err := f.s.SetSessionOffline(f.nodeA, worker); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(2 * time.Hour)

	if _, err := f.s.ExpireStarts(0); err != nil {
		t.Fatal(err)
	}
	if state, reason := startStateOf(t, f, "q_stale"); state != "not_started" || reason == "" {
		t.Errorf("stale start: state %q reason %q, want not_started with a reason", state, reason)
	}
}

// A start with no session yet can be queued by an older machine, which holds it
// until it can launch. It is not ended for waiting, however long.
func TestOpenStartWithoutASessionIsKept(t *testing.T) {
	t.Parallel()
	f := newStartsFixture(t)
	if err := f.s.trackWorkerStart("q_queued", f.nodeA, f.b, "shop", "codex", ""); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(2 * time.Hour)

	if _, err := f.s.ExpireStarts(0); err != nil {
		t.Fatal(err)
	}
	if state, _ := startStateOf(t, f, "q_queued"); state != "open" {
		t.Errorf("queued start without a session: state %q, want open", state)
	}
}

// A start is not ended before a default launch can finish: its machine gets its
// whole start timeout (10 minutes by default) first.
func TestOpenStartWithinTheLimitIsKept(t *testing.T) {
	t.Parallel()
	f := newStartsFixture(t)
	if err := f.s.trackWorkerStart("q_young", f.nodeA, f.b, "shop", "codex", ""); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(30 * time.Minute)

	if _, err := f.s.ExpireStarts(0); err != nil {
		t.Fatal(err)
	}
	if state, _ := startStateOf(t, f, "q_young"); state != "open" {
		t.Errorf("start within its limit: state %q, want open", state)
	}
}

// A worker that is still running keeps its start, however old: its machine will
// report the start, or the worker's end will close it.
func TestOpenStartOfALiveWorkerIsKept(t *testing.T) {
	t.Parallel()
	f := newStartsFixture(t)
	worker := workerOf(t, f)
	trackBoundStart(t, f, "q_live", worker)
	f.clock.advance(2 * time.Hour)

	if _, err := f.s.ExpireStarts(0); err != nil {
		t.Fatal(err)
	}
	if state, _ := startStateOf(t, f, "q_live"); state != "open" {
		t.Errorf("start of a running worker: state %q, want open", state)
	}
}

// A continue starts a worker on a session whose earlier run has ended, and the
// session stays ended in the gateway until the machine starts the run again. An
// earlier run's end must not end the continue's start.
func TestStartOfAContinuedWorkerIsNotEndedByItsEarlierRun(t *testing.T) {
	t.Parallel()
	f := newStartsFixture(t)
	worker := workerOf(t, f)
	endWorker(t, f, worker)
	f.clock.advance(5 * time.Second)
	trackBoundStart(t, f, "q_continue", worker)

	if _, err := f.s.ExpireStarts(0); err != nil {
		t.Fatal(err)
	}
	if state, _ := startStateOf(t, f, "q_continue"); state != "open" {
		t.Errorf("continue start: state %q, want open", state)
	}
}

// Two starts that name one session are listed once.
func TestStartingListShowsASessionOnce(t *testing.T) {
	t.Parallel()
	f := newStartsFixture(t)
	worker := workerOf(t, f)
	trackBoundStart(t, f, "q_first", worker)
	f.clock.advance(time.Second)
	trackBoundStart(t, f, "q_second", worker)

	var listed []string
	starts, err := f.g.workers().PendingStarts()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range starts {
		if p.State == protocol.StartStarting && p.SessionID == worker {
			listed = append(listed, p.ID)
		}
	}
	if len(listed) != 1 {
		t.Errorf("the session is listed %d times (%v), want once", len(listed), listed)
	}
}
