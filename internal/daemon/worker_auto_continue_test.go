package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// autoContinueOff is the caller's explicit "tell me at once" setting.
func autoContinueOff() *bool {
	off := false
	return &off
}

// A partial hand-back gets one automatic continue, then another, and only the
// third stop reaches the caller, with the count. The automatic continues are
// kept apart from the caller's rework counters and show in the track record.
func TestAutoContinuePartialHandbackStopsAtTwo(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.IdleNotice = time.Hour // this test is about hand-backs, not idleness
	w := startWorkerNode(t, g, set, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)

	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "FAKE:handback FAKE:partial do half the task"})

	// The worker hands back again as soon as it gets a continue, so the count
	// can pass 1 and 2 between two polls on a busy machine. Wait for the count
	// to reach each value, never to equal it. That no notice went out before
	// the third hand-back is checked at the end: the caller must get exactly
	// one, and it must say 2 auto-continues.
	eventually(t, "the first automatic continue", func() bool {
		return reworkRow(t, w, res.SessionID).AutoContinueCount >= 1 && fakeAutoContinueCount(repo) >= 1
	})
	eventually(t, "the second automatic continue", func() bool {
		return reworkRow(t, w, res.SessionID).AutoContinueCount >= 2 && fakeAutoContinueCount(repo) >= 2
	})

	// The third partial hand-back is not continued: the caller is told.
	n := w.waitNotice(t, 1)[0]
	if !strings.Contains(n.Body, "status: done") {
		t.Errorf("the notice does not say the run is done:\n%s", n.Body)
	}
	if !strings.Contains(n.Body, "auto-continues: 2") {
		t.Errorf("the notice facts do not carry the automatic continues:\n%s", n.Body)
	}
	eventually(t, "the worker ends after the third partial hand-back", func() bool { return w.d.workerCount() == 0 })
	if got := len(w.notices(t)); got != 1 {
		t.Fatalf("the caller got %d notices, want only the one for the third hand-back", got)
	}
	row := reworkRow(t, w, res.SessionID)
	if row.AutoContinueCount != 2 || row.AutoContinueRun != 2 {
		t.Errorf("the worker record: auto continues %d/%d", row.AutoContinueCount, row.AutoContinueRun)
	}
	// They are not the caller's continues: the caller sent no message.
	if row.Continue != 0 || row.Fix != 0 || row.ContinueRun != 0 || row.FixRun != 0 {
		t.Errorf("automatic continues counted as caller rework: %+v", row)
	}

	// The gateway's track record shows them apart from continue and fix.
	eventually(t, "the automatic continues reach the track record", func() bool {
		tr, ok, err := g.gw.Store().TrackRecord(w.d.NodeID(), "opencode", "fake/m1", 30*24*time.Hour)
		return err == nil && ok && tr.AutoContinue == 2
	})
	tr, ok, err := g.gw.Store().TrackRecord(w.d.NodeID(), "opencode", "fake/m1", 30*24*time.Hour)
	if err != nil || !ok {
		t.Fatalf("track record: %v %v", ok, err)
	}
	if tr.Continue != 0 || tr.Fix != 0 {
		t.Errorf("automatic continues leaked into the caller counters: %+v", tr)
	}
	if line := tr.Line(); !strings.Contains(line, "2 auto-continues") {
		t.Errorf("track record line: %q", line)
	}
}

// auto_continue false keeps the old behavior: the first partial hand-back is
// reported to the caller at once.
func TestAutoContinueOffSendsNoContinue(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)

	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "FAKE:handback FAKE:partial do half", AutoContinue: autoContinueOff()})

	n := w.waitNotice(t, 1)[0]
	if strings.Contains(n.Body, "automatic continue") || strings.Contains(n.Body, "auto-continues:") {
		t.Errorf("a notice for a worker with auto_continue false mentions automatic continues:\n%s", n.Body)
	}
	eventually(t, "the worker ends", func() bool { return w.d.workerCount() == 0 })
	row := reworkRow(t, w, res.SessionID)
	if row.AutoContinue {
		t.Error("the worker record lost auto_continue false")
	}
	if row.AutoContinueCount != 0 || row.AutoContinueRun != 0 {
		t.Errorf("auto continues were sent while they were off: %+v", row)
	}
	if got := fakeAutoContinueCount(repo); got != 0 {
		t.Fatalf("the worker got %d automatic continues, want none", got)
	}
}

// A worker that goes idle without a hand-back also gets automatic continues,
// and only after the second one is the caller told.
func TestAutoContinueIdleWithoutHandback(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.IdleNotice = 150 * time.Millisecond
	w := startWorkerNode(t, g, set, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)

	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "FAKE:ignore keep quiet"})

	// The idle period is 150 ms, and the second continue follows it. The count
	// moves on before the fake writes its file, so a busy machine can make the
	// second continue land before the test's poll sees the first one. Wait for
	// each value to be reached, never to equal it.
	eventually(t, "the first automatic continue from idleness", func() bool {
		row := reworkRow(t, w, res.SessionID)
		return row.AutoContinueCount >= 1 && fakeAutoContinueCount(repo) >= 1
	})
	eventually(t, "the second automatic continue from idleness", func() bool {
		row := reworkRow(t, w, res.SessionID)
		return row.AutoContinueCount >= 2 && fakeAutoContinueCount(repo) >= 2
	})
	if got := fakeAutoContinueCount(repo); got != 2 {
		t.Fatalf("the worker got %d automatic continues, want 2", got)
	}
	// Only the third idle period reaches the caller. The auto-continues line
	// also shows that the caller was told once, at the end.
	n := w.waitNotice(t, 1)[0]
	if !strings.Contains(n.Body, "status: idle without hand-back") || !strings.Contains(n.Body, "auto-continues: 2") {
		t.Errorf("the idle notice does not carry the automatic continues:\n%s", n.Body)
	}
	if got := len(w.notices(t)); got != 1 {
		t.Errorf("the caller got %d notices, want exactly one", got)
	}
}

// A worker whose model call failed is never continued: it did not stop early,
// it failed.
func TestAutoContinueFailedWorkerGetsNone(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.Idle = time.Hour
	w := startWorkerNode(t, g, set, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)

	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "FAKE:modelfail do it"})
	w.workerStopped(t, g, protocol.StopModelFails)
	n := w.waitNotice(t, 1)[0]
	if !strings.Contains(n.Body, "status: failed") {
		t.Errorf("notice:\n%s", n.Body)
	}
	row := reworkRow(t, w, res.SessionID)
	if row.AutoContinueCount != 0 || row.AutoContinueRun != 0 {
		t.Errorf("a failed worker got an automatic continue: %+v", row)
	}
	if got := fakeAutoContinueCount(repo); got != 0 {
		t.Fatalf("a failed worker got %d automatic continues, want none", got)
	}
}

// A Codex worker reports "complete: no", gets an automatic continue, and the
// report of that next turn reaches the caller as a hand-back. The continue
// comes from the reserved agent-net sender; the report must still go to the
// caller, not back to that sender (v0.4.93 and earlier: "unknown recipient
// session", and the caller was told "idle without hand-back").
func TestAutoContinueCodexReportReachesTheCaller(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.IdleNotice = time.Hour
	w := startCodexNode(t, g, set)
	repo := newRepo(t, "shop")
	w.register(t, repo)

	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "codex", Model: "gpt-fake", Task: "FAKE:partial do half the task"})
	n := w.waitNotice(t, 1)[0]
	if strings.Contains(n.Body, "idle without hand-back") || !strings.Contains(n.Body, "status: done") {
		t.Fatalf("the caller did not get the hand-back after the automatic continue:\n%s", n.Body)
	}
	if row := reworkRow(t, w, res.SessionID); row.AutoContinueCount != 1 {
		t.Errorf("automatic continues: %d, want 1", row.AutoContinueCount)
	}
}

// A worker whose model the owner paused gets no automatic continue: the daemon
// reads the owner's scores from the gateway first (decision 0188). The Codex
// worker's turn still runs, so a continue would only join its queue.
func TestAutoContinueSkipsAPausedModel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/scores" {
			http.NotFound(rw, r)
			return
		}
		rw.Write([]byte(`[{"match":"gpt-6.1-terra","score":0,"source":"owner"}]`))
	}))
	t.Cleanup(srv.Close)
	st, err := openState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.close() })
	d := &Daemon{cfg: Config{GatewayURL: srv.URL, Token: "test-token"}, client: srv.Client(), st: st, workers: map[string]*worker{}}
	w := &worker{id: "w_paused", sessionID: "s_paused", harness: "codex", model: "gpt-6.1-terra:high", autoContinue: true}
	w.codex = &codexConn{d: d, w: w, running: true}
	d.workers[w.id] = w

	if d.tryAutoContinue(t.Context(), w) {
		t.Fatal("a paused model got an automatic continue")
	}
	if len(w.codex.queue) != 0 || w.autoContinueCount != 0 {
		t.Fatalf("a paused model got an automatic continue: %d queued, count %d", len(w.codex.queue), w.autoContinueCount)
	}
}

// The hand-back reply to a partial report that the daemon keeps running says
// so. The worker reads that reply, so it must not look like a failed delivery.
func TestAutoContinuePartialHandbackReplySaysItKeepsRunning(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.IdleNotice = time.Hour // this test is about the reply, not idleness
	w := startWorkerNode(t, g, set, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "FAKE:ignore build it"})

	notComplete := false
	out, err := w.d.handback(context.Background(), res.SessionID, protocol.WorkerHandbackRequest{
		Status: protocol.StatusDone, Report: "half done", Complete: &notComplete})
	if err != nil {
		t.Fatalf("handback: %v", err)
	}
	if !out.AutoContinued || out.Complete || out.Note == "" {
		t.Fatalf("reply to a partial hand-back that was kept running: %+v", out)
	}
	if got := len(w.notices(t)); got != 0 {
		t.Fatalf("the caller got %d notices for a hand-back that was kept running", got)
	}
}
