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

// listedStarts lists, in any state, the pending starts that name the ref or the
// session. agent_workers_find reads these, and marks a worker failed from one.
func listedStarts(t *testing.T, f *startsFixture, ref, session string) []string {
	t.Helper()
	starts, err := f.g.workers().PendingStarts()
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, p := range starts {
		if p.ID == ref || p.SessionID == session {
			listed = append(listed, p.State+" "+p.ID)
		}
	}
	return listed
}

// A machine that ran its worker never reports the start once the machine is gone.
// The worker ran, so the start succeeded: the gateway closes it as a normal start
// closes, with no reason, and nothing lists it as starting or failed.
func TestStartWhoseWorkerEndedIsClosed(t *testing.T) {
	t.Parallel()
	f := newStartsFixture(t)
	worker := workerOf(t, f)
	trackBoundStart(t, f, "q_ended", worker)
	f.clock.advance(time.Minute)
	endWorker(t, f, worker)

	if _, err := f.s.ExpireStarts(0); err != nil {
		t.Fatal(err)
	}
	if state, reason := startStateOf(t, f, "q_ended"); state != "closed" || reason != "" {
		t.Errorf("start of an ended worker: state %q reason %q, want closed with no reason", state, reason)
	}
	if listed := listedStarts(t, f, "q_ended", worker); len(listed) != 0 {
		t.Errorf("pending starts still name the ended worker's start: %v, want none", listed)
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

// A late not_started report for a start whose worker ended is refused. The start
// is closed because its worker started, so the refusal must not say the worker is
// running: it ended.
func TestLateNotStartedOfEndedWorkerIsRefusedAsClosed(t *testing.T) {
	t.Parallel()
	f := newStartsFixture(t)
	worker := workerOf(t, f)
	trackBoundStart(t, f, "q_ended", worker)
	f.clock.advance(time.Minute)
	endWorker(t, f, worker)
	if _, err := f.s.ExpireStarts(0); err != nil {
		t.Fatal(err)
	}

	err := f.g.workers().NotStarted(t.Context(), f.nodeA, protocol.WorkerNotStarted{Ref: "q_ended"})
	const want = "the start q_ended is closed because its worker started, so it did start"
	if err == nil || err.Error() != want {
		t.Errorf("late not_started of an ended worker: err %v, want %q", err, want)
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
