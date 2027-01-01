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

// A partial hand-back (status done, complete false) reaches the caller at once
// with its report, sends the worker no automatic continue, and lets the caller
// continue the worker afterwards.
func TestPartialHandbackReachesCallerAtOnce(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.IdleNotice = time.Hour // this test is about hand-backs, not idleness
	w := startWorkerNode(t, g, set, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)

	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "FAKE:handback FAKE:partial do half the task"})

	n := w.waitNotice(t, 1)[0]
	if !strings.Contains(n.Body, "status: done") {
		t.Errorf("the notice does not say the run is done:\n%s", n.Body)
	}
	if strings.Contains(n.Body, "auto-continues:") || strings.Contains(n.Body, "automatic continue") {
		t.Errorf("the partial hand-back notice mentions automatic continues:\n%s", n.Body)
	}
	eventually(t, "the worker ends after the partial hand-back", func() bool { return w.d.workerCount() == 0 })
	if got := len(w.notices(t)); got != 1 {
		t.Fatalf("the caller got %d notices, want 1", got)
	}
	if got := fakeAutoContinueCount(repo); got != 0 {
		t.Fatalf("the worker got %d automatic continues, want 0", got)
	}
	row := reworkRow(t, w, res.SessionID)
	if row.AutoContinueCount != 0 || row.AutoContinueRun != 0 {
		t.Errorf("the worker record: auto continues %d/%d, want 0/0", row.AutoContinueCount, row.AutoContinueRun)
	}
	if row.Continue != 0 || row.Fix != 0 || row.ContinueRun != 0 || row.FixRun != 0 {
		t.Errorf("caller rework counters should be zero: %+v", row)
	}

	// The caller can continue the worker afterwards.
	cont, err := w.startDefault(protocol.WorkerStartRequest{Continue: res.SessionID, Task: "FAKE:handback finish the rest"})
	if err != nil {
		t.Fatalf("continue worker: %v", err)
	}
	if cont.SessionID == "" {
		t.Fatal("continue did not start a new worker")
	}
	n2 := w.waitNotice(t, 2)[1]
	if !strings.Contains(n2.Body, "status: done") {
		t.Errorf("continued worker notice:\n%s", n2.Body)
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

// A Codex worker reports "complete: no". The report reaches the caller at once
// as a hand-back, with no automatic continue.
func TestCodexPartialHandbackReachesCallerAtOnce(t *testing.T) {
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
		t.Fatalf("the caller did not get the partial hand-back:\n%s", n.Body)
	}
	if strings.Contains(n.Body, "auto-continues:") {
		t.Errorf("the partial hand-back notice mentions automatic continues:\n%s", n.Body)
	}
	eventually(t, "the Codex worker ends after the partial hand-back", func() bool { return w.d.workerCount() == 0 })
	if row := reworkRow(t, w, res.SessionID); row.AutoContinueCount != 0 {
		t.Errorf("automatic continues: %d, want 0", row.AutoContinueCount)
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

// A partial hand-back delivers the report to the caller at once and does not
// hold it back with a kept-running note.
func TestPartialHandbackReplyDeliversAtOnce(t *testing.T) {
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
	if out.Sent == nil || out.Complete || out.Note != "" {
		t.Fatalf("reply to a partial hand-back: %+v, want delivered with no held note", out)
	}
	if got := len(w.notices(t)); got != 1 {
		t.Fatalf("the caller got %d notices, want 1", got)
	}
	if !strings.Contains(w.notices(t)[0].Body, "half done") {
		t.Fatalf("notice missing report:\n%s", w.notices(t)[0].Body)
	}
	if row := reworkRow(t, w, res.SessionID); row.AutoContinueCount != 0 {
		t.Errorf("automatic continues: %d, want 0", row.AutoContinueCount)
	}
}

// A partial hand-back auto-continues its own queued message. The harness can
// report idle while the hand-back is still being recorded, so that report
// must start the automatic continue instead of dropping it because the worker
// is handing back.
func TestAutoContinueQueuedDuringHandbackStartsOnIdle(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t, &fakeAdapter{})
	d := r.recv.d
	m := r.store(t, "auto-continue-during-handback")
	w := &worker{id: "w_auto_handback", harness: "opencode", sessionID: r.to, owner: r.sender,
		autoContinue: true, turnActive: true, handingBack: true}
	d.wmu.Lock()
	d.workers[w.id] = w
	d.wmu.Unlock()
	defer func() {
		d.wmu.Lock()
		delete(d.workers, w.id)
		d.wmu.Unlock()
	}()
	queued, retry := d.queueAutoTurn(w, m)
	if !queued || retry {
		t.Fatalf("the automatic continue was not queued during the hand-back: queued=%v retry=%v", queued, retry)
	}
	d.bgMu.Lock()
	unlocked := false
	unlock := func() {
		if !unlocked {
			unlocked = true
			d.bgMu.Unlock()
		}
	}
	defer unlock()
	idleDone := make(chan bool, 1)
	go func() { idleDone <- d.openCodeTurnIdle(r.to) }()
	eventually(t, "the automatic continue starts while the hand-back is recorded", func() bool {
		d.wmu.Lock()
		defer d.wmu.Unlock()
		return w.turnAwaitingStart && w.turnMessageID == m.ID && len(w.turnQueue) == 0
	})
	unlock()
	if !<-idleDone {
		t.Fatal("the idle report did not start the automatic continue")
	}
}

// A hand-back retires caller messages that waited in the turn queue. The
// daemon's own automatic continue is not a caller message: it is not marked
// delivered, logged as retired, or named in the notice.
func TestHandbackRetiresCallerMessagesButNotAutomaticContinues(t *testing.T) {
	d, _ := handbackRecordDaemon(t)
	w := &worker{id: "w_caller_auto", harness: "opencode", sessionID: "s_caller_auto", owner: "s_owner", project: "demo"}
	d.workers = map[string]*worker{w.id: w}
	caller := protocol.Message{ID: protocol.NewID("m"), From: w.owner, To: w.sessionID, Type: protocol.TypeRequest, Body: "a caller message"}
	auto := protocol.Message{ID: protocol.NewID("m"), From: "agent-net", FromName: "agent-net", FromHarness: "agent-net",
		To: w.sessionID, Type: protocol.TypeNotification, Body: "continue"}
	d.wmu.Lock()
	w.turnQueue = []protocol.Message{caller}
	w.turnActive = true
	d.wmu.Unlock()
	if queued, retry := d.queueAutoTurn(w, auto); !queued || retry {
		t.Fatalf("the automatic continue was not queued: queued=%v retry=%v", queued, retry)
	}
	notice := handBack(t, d, w, protocol.WorkerHandbackRequest{Report: "half done", Status: protocol.StatusDone})
	if !strings.Contains(notice, caller.ID) {
		t.Errorf("the notice does not name the caller message %s:\n%s", caller.ID, notice)
	}
	if strings.Contains(notice, auto.ID) {
		t.Errorf("the notice names the daemon's automatic continue %s:\n%s", auto.ID, notice)
	}
	if !d.st.isDelivered(caller.ID) {
		t.Error("the caller message was not retired")
	}
	if d.st.isDelivered(auto.ID) {
		t.Error("the daemon's automatic continue was retired")
	}
	d.wmu.Lock()
	retiredCaller, retiredAuto := w.retiredTurns[caller.ID], w.retiredTurns[auto.ID]
	d.wmu.Unlock()
	if !retiredCaller || retiredAuto {
		t.Errorf("retired turns: caller=%v auto=%v", retiredCaller, retiredAuto)
	}
}
