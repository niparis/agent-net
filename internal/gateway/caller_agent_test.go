package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/sqlitecache"
)

// callerAgentRig is a delivery rig whose caller belongs to the agent "alpha".
// Machine a answers session wakes, and every woken session id lands in wakes.
type callerAgentRig struct {
	*deliveryRig
	second string
	wakes  chan string
}

// sessionOfAgent starts a session on machine a and gives it the agent's
// identity, as a real session has.
func (r *deliveryRig) sessionOfAgent(harness, native, agent string) string {
	r.t.Helper()
	id, err := r.s.UpsertSession(r.a, protocol.SessionInfo{Harness: harness, NativeID: native, Repo: protocol.RepoInfo{Project: "demo"}})
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err = r.s.db.Exec(`UPDATE sessions SET agent_id=? WHERE id=?`, agent, id); err != nil {
		r.t.Fatal(err)
	}
	return id
}

// moveToAgent puts a session under another agent. A rig puts every session of
// the repo "demo" under one agent, and sessions of one agent share the
// caller's steps.
func (r *deliveryRig) moveToAgent(session, agent string) {
	r.t.Helper()
	if err := r.s.AddArchitect(agent, "owner"); err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.s.db.Exec(`UPDATE sessions SET agent_id=? WHERE id=?`, agent, session); err != nil {
		r.t.Fatal(err)
	}
}

func newCallerAgentRig(t *testing.T) *callerAgentRig {
	t.Helper()
	r := &callerAgentRig{deliveryRig: newDeliveryRig(t), wakes: make(chan string, 8)}
	r.g.logger = log.New(io.Discard, "", 0)
	resetTestConns(r.g)
	fakeOwnerNode(t, r.g, r.a, func(h protocol.Header, raw []byte) error {
		if h.Type == protocol.FrameSessionWake {
			var p struct {
				SessionID string `json:"session_id"`
			}
			if err := json.Unmarshal(raw, &p); err != nil {
				return err
			}
			r.wakes <- p.SessionID
		}
		return nil
	})
	if err := r.s.AddArchitect("alpha", "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.Exec(`UPDATE sessions SET agent_id='alpha' WHERE id=?`, r.caller); err != nil {
		t.Fatal(err)
	}
	r.second = r.sessionOfAgent("claude", "second", "alpha")
	return r
}

// submitAs submits a change whose caller is the given session.
func (r *callerAgentRig) submitAs(caller, branch, head string) string {
	q := r.workerSubmit(branch, head)
	q.SessionID = caller
	return r.submit(r.a, q).Change.Change.ID
}

func (r *callerAgentRig) accept(session, change, commit string) (protocol.StepReportResult, error) {
	return r.report(r.a, protocol.StepReportRequest{SessionID: session, ChangeID: change, StepRef: stepAccept, Result: protocol.StepResultPass, Commit: commit})
}

func (r *callerAgentRig) stepMessageCount(session string) int {
	r.t.Helper()
	var n int
	if err := r.s.db.QueryRow(`SELECT count(*) FROM `+stepNoticesSQL+` WHERE session_id=?`, session).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *callerAgentRig) waitWake() string {
	r.t.Helper()
	select {
	case id := <-r.wakes:
		return id
	case <-time.After(2 * time.Second):
		r.t.Fatal("no session wake")
		return ""
	}
}

// The waiting-work read runs on every step dispatch, so the same line must be
// logged once, not on every read, and again only when its text changes.
func TestWaitingWorkLogsOneProjectOnce(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	var out bytes.Buffer
	r.g.logger = log.New(&out, "", 0)
	addWaiting := func(change string, at time.Time) {
		t.Helper()
		var revision int64
		if err := r.s.db.QueryRow(`SELECT revision FROM delivery_changes WHERE id=?`, change).Scan(&revision); err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.db.Exec(`INSERT OR REPLACE INTO delivery_step_tasks
			(change_id,revision,step,for_step,after_merge,owner_node,claimed_by,created_at)
			VALUES(?,?,'test','',0,'/caller','',?)`, change, revision, at.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	count := func() int { return strings.Count(out.String(), "event=delivery.waiting_work") }
	first := r.submit(r.a, r.workerSubmit("feature/wait-one", commitA)).Change.Change.ID
	addWaiting(first, r.clk.t.Add(-25*time.Hour))
	// The caller and every session of its Agent are offline, as in the report.
	if _, err := r.s.db.Exec(`UPDATE sessions SET online=0 WHERE id=? OR agent_id='demo'`, r.caller); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		r.g.syncWaitingWorkAsks()
	}
	if got := count(); got != 1 {
		t.Fatalf("three reads logged the project %d times, want once:\n%s", got, out.String())
	}
	// One more waiting change changes the text, so it is logged again.
	second := r.submit(r.a, r.workerSubmit("feature/wait-two", commitA)).Change.Change.ID
	addWaiting(second, r.clk.t.Add(-25*time.Hour))
	r.g.syncWaitingWorkAsks()
	if got := count(); got != 2 {
		t.Fatalf("the changed text was not logged: %d lines\n%s", got, out.String())
	}
	// Nothing waits any more: the next appearance is a new condition.
	for _, id := range []string{first, second} {
		addWaiting(id, r.clk.t)
	}
	r.g.syncWaitingWorkAsks()
	if got := count(); got != 2 {
		t.Fatalf("a cleared project logged again: %d lines\n%s", got, out.String())
	}
	addWaiting(first, r.clk.t.Add(-25*time.Hour))
	r.g.syncWaitingWorkAsks()
	if got := count(); got != 3 {
		t.Fatalf("the returned project was not logged: %d lines\n%s", got, out.String())
	}
}

func TestCallerStepOfferedToLiveSessionOfCallerAgent(t *testing.T) {
	r := newCallerAgentRig(t)
	if err := r.s.SetSessionOffline(r.a, r.caller); err != nil {
		t.Fatal(err)
	}
	id := r.submitAs(r.caller, "feature/offered", commitA)
	r.g.dispatchStepTasks(context.Background())
	var body string
	if err := r.s.db.QueryRow(`SELECT m.body FROM `+stepNoticesSQL+` d JOIN messages m ON m.id=d.message_id WHERE d.session_id=?`, r.second).Scan(&body); err != nil {
		t.Fatalf("live session of the caller's agent got no task: %v", err)
	}
	if !strings.Contains(body, id) {
		t.Fatalf("task for the second session does not name %s: %s", id, body)
	}
	if n := r.stepMessageCount(r.caller); n != 0 {
		t.Fatalf("offline caller session got %d task messages", n)
	}
	var wakes int
	if err := r.s.db.QueryRow(`SELECT count(*) FROM sessions WHERE id=? AND wake_attempted_at>0`, r.caller).Scan(&wakes); err != nil || wakes != 0 {
		t.Fatalf("offline caller was woken although its agent has a live session: %d, %v", wakes, err)
	}
}

func TestSecondSessionOfCallerAgentReportsCallerStep(t *testing.T) {
	r := newCallerAgentRig(t)
	id := r.submitAs(r.caller, "feature/second", commitA)
	res, err := r.accept(r.second, id, commitA)
	if err != nil {
		t.Fatalf("second session of the caller's agent refused: %v", err)
	}
	if res.Evidence.By != r.second {
		t.Fatalf("accept recorded by %q, want %q", res.Evidence.By, r.second)
	}
}

func TestCallerResolutionUsesOpenTransactionWithReadPool(t *testing.T) {
	r := newCallerAgentRig(t)
	if r.s.db.r.Load() == nil {
		t.Fatal("test needs an open read pool")
	}
	id := r.submitAs(r.caller, "feature/transaction-holder", commitA)
	c := r.get(id).Change
	tx, err := r.s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE sessions SET agent_id=NULL WHERE id=?`, r.caller); err != nil {
		t.Fatal(err)
	}
	h, err := resolveCallerHolder(tx, r.caller, protocol.StepAccept)
	if err != nil || h.byParent || h.session != r.caller {
		t.Fatalf("holder = %+v, %v", h, err)
	}
	acts, err := sessionActsForCaller(tx, c, stepAccept, r.second)
	if err != nil || acts {
		t.Fatalf("second session acts = %v, %v", acts, err)
	}
}

func TestOtherAgentCannotReportOrClaimCallerStep(t *testing.T) {
	r := newCallerAgentRig(t)
	id := r.submitAs(r.caller, "feature/other", commitA)
	if err := r.s.AddArchitect("beta", "owner"); err != nil {
		t.Fatal(err)
	}
	other := r.sessionOfAgent("claude", "other", "beta")
	if _, err := r.accept(other, id, commitA); err == nil || !strings.Contains(err.Error(), "owned by the caller") {
		t.Fatalf("report by another agent = %v, want owned by the caller", err)
	}
	if _, err := r.s.ClaimStep(r.a, protocol.StepClaimRequest{SessionID: other, ChangeID: id, StepRef: stepAccept, Commit: commitA}); err == nil {
		t.Fatal("another agent claimed the caller's step")
	}
}

// offlineCodexCaller is the only session of agent "alpha" besides its live
// claude sessions, which the caller tests put offline.
func (r *callerAgentRig) onlyOfflineSession(harness string) string {
	r.t.Helper()
	id := r.sessionOfAgent(harness, "only-"+harness, "alpha")
	for _, s := range []string{r.caller, r.second} {
		if err := r.s.SetSessionOffline(r.a, s); err != nil {
			r.t.Fatal(err)
		}
	}
	if err := r.s.SetSessionOffline(r.a, id); err != nil {
		r.t.Fatal(err)
	}
	return id
}

func TestOfflineStepWakeDoesNotLoadAgentPlacement(t *testing.T) {
	r := newCallerAgentRig(t)
	caller := r.onlyOfflineSession("codex")
	id := r.submitAs(caller, "feature/wake-placement", commitA)
	if _, err := r.s.db.Exec(`UPDATE delivery_step_tasks SET urgent=1 WHERE change_id=?`, id); err != nil {
		t.Fatal(err)
	}
	snap, err := callerLeadsJSON(r.s.db)
	if err != nil {
		t.Fatal(err)
	}
	var reads, agents int
	r.s.connector.SetObserver(func(st sqlitecache.Statement) {
		if strings.Contains(st.Query, "WHERE s.archived_at=0 AND s.id = ?") {
			agents++
		}
		if strings.Contains(st.Query, "SELECT id, role FROM agents WHERE tombstone=0 ORDER BY id") {
			reads++
		}
	})
	r.g.wakeOfflineStepOwners(context.Background(), 0, snap)
	r.s.connector.SetObserver(nil)
	if agents != 1 || reads != 0 {
		t.Fatalf("offline step wake loaded %d agents and placement %d times", agents, reads)
	}
}

func TestOfflineCallerAgentWokenOnceWithItsWaitingSteps(t *testing.T) {
	r := newCallerAgentRig(t)
	caller := r.onlyOfflineSession("codex")
	first := r.submitAs(caller, "feature/wake-1", commitA)
	second := r.submitAs(caller, "feature/wake-2", commitB)
	r.g.dispatchStepTasks(context.Background())
	var n int
	if err := r.s.db.QueryRow(`SELECT count(*) FROM messages WHERE recipient=? AND idem_key LIKE 'delivery:agentwake:%'`, caller).Scan(&n); err != nil || n != 0 {
		t.Fatalf("agent was woken before the stuck limit: %d, %v", n, err)
	}
	r.clk.advance(13 * time.Hour)
	r.g.dispatchStepTasks(context.Background())
	if id := r.waitWake(); id != caller {
		t.Fatalf("woke %s, want %s", id, caller)
	}
	var body string
	if err := r.s.db.QueryRow(`SELECT body FROM messages WHERE recipient=? AND idem_key LIKE 'delivery:agentwake:%'`, caller).Scan(&body); err != nil {
		t.Fatalf("no wake message with the list: %v", err)
	}
	for _, id := range []string{first, second} {
		if !strings.Contains(body, id) {
			t.Fatalf("wake message misses %s: %s", id, body)
		}
	}
	r.g.dispatchStepTasks(context.Background())
	if err := r.s.db.QueryRow(`SELECT count(*) FROM messages WHERE idem_key LIKE 'delivery:agentwake:%'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("wake messages after a second pass = %d, want 1 (%v)", n, err)
	}
}

// leadOf makes agent "lead" the lead of demo and starts one live session of it.
func (r *callerAgentRig) leadOf() string {
	r.t.Helper()
	leadDemoWith(r.t, r.deliveryRig, "lead")
	return agentSessionOn(r.t, r.deliveryRig, r.a, "lead")
}

func TestNonWakeableCallerAgentStepsGoToRepoLead(t *testing.T) {
	r := newCallerAgentRig(t)
	caller := r.onlyOfflineSession("pi")
	// The machine refused to resume the agent's other sessions.
	for _, id := range []string{r.caller, r.second} {
		if _, err := r.s.db.Exec(`UPDATE sessions SET wake_failed_at=?,wake_failed_reason='test' WHERE id=?`, r.clk.t.UnixNano(), id); err != nil {
			t.Fatal(err)
		}
	}
	lead := r.leadOf()
	id := r.submitAs(caller, "feature/lead", commitA)
	if _, err := r.accept(lead, id, commitA); err == nil {
		t.Fatal("the repo lead acted on a caller step before the offer")
	}
	r.clk.advance(13 * time.Hour)
	r.g.dispatchStepTasks(context.Background())
	var body string
	if err := r.s.db.QueryRow(`SELECT m.body FROM `+stepNoticesSQL+` d JOIN messages m ON m.id=d.message_id WHERE d.session_id=?`, lead).Scan(&body); err != nil || !strings.Contains(body, id) {
		t.Fatalf("lead was not offered %s: %q, %v", id, body, err)
	}
	if res, err := r.accept(lead, id, commitA); err != nil || res.Evidence.By != lead {
		t.Fatalf("lead accept = %+v, %v", res, err)
	}
}

func TestUnansweredWakeFallsBackToRepoLead(t *testing.T) {
	r := newCallerAgentRig(t)
	caller := r.onlyOfflineSession("codex")
	lead := r.leadOf()
	id := r.submitAs(caller, "feature/unanswered", commitA)
	r.clk.advance(13 * time.Hour)
	r.g.dispatchStepTasks(context.Background())
	if got := r.waitWake(); got != caller {
		t.Fatalf("woke %s, want %s", got, caller)
	}
	if _, err := r.accept(lead, id, commitA); err == nil {
		t.Fatal("lead was offered the step while the wake was still under way")
	}
	// The wake window passes and nobody of the agent is online.
	r.clk.advance(wakeTimeout + time.Minute)
	r.g.dispatchStepTasks(context.Background())
	if _, err := r.accept(lead, id, commitA); err != nil {
		t.Fatalf("lead refused after the wake window: %v", err)
	}
}

// callerTaskOwner of a step, or "" when the step has no task.
func (r *callerAgentRig) taskOwner(change string, ref protocol.StepRef) string {
	r.t.Helper()
	var owner string
	err := r.s.db.QueryRow(`SELECT owner_node FROM delivery_step_tasks WHERE change_id=? AND step=? AND for_step=? AND after_merge=?`,
		change, ref.Step, ref.For, boolInt(ref.AfterMerge)).Scan(&owner)
	if err != nil && err.Error() != "sql: no rows in result set" {
		r.t.Fatal(err)
	}
	return owner
}

// Every step of this pipeline is owned by the caller, so none is shared. The
// caller still gets a task for accept, and later for release and verify.
func TestCallerOnlyPipelineQueuesStepTasks(t *testing.T) {
	r := newCallerAgentRig(t)
	id := r.submitAs(r.caller, "feature/caller-only", commitA)
	if got := r.taskOwner(id, stepAccept); got != callerTaskOwner {
		t.Fatalf("accept task owner = %q, want %q", got, callerTaskOwner)
	}
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: id, StepRef: stepAccept, Result: protocol.StepResultPass, Commit: commitA})
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: id, StepRef: protocol.StepRef{Step: protocol.StepTest}, Result: protocol.StepResultPass, Commit: commitA,
		Fields: map[string]string{protocol.FieldSuite: protocol.SuiteFull}})
	r.mustReport(r.a, mergeReport(protocol.Change{ID: id}, r.caller))
	for _, ref := range []protocol.StepRef{ciTestRef, releaseRef, verifyRef} {
		if got := r.taskOwner(id, ref); got != callerTaskOwner {
			t.Fatalf("%s task owner = %q, want %q", ref, got, callerTaskOwner)
		}
		fields := map[string]string{}
		if ref == ciTestRef {
			fields[protocol.FieldSuite] = protocol.SuiteFull
		}
		r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: id, StepRef: ref, Result: protocol.StepResultPass, Commit: commitMerged, Fields: fields})
	}
}

// The project's merger is a session of the same agent as the caller. It owns
// the merge step, so it is never handed the caller's steps and may not act on
// them. With the caller offline the steps follow the wake and the lead.
func TestMergerSessionOfCallerAgentNeverGetsCallerSteps(t *testing.T) {
	r := newCallerAgentRig(t)
	merger := r.second
	if err := r.s.SetMerger(protocol.MergerSetRequest{Project: "demo", NodeID: r.a, SessionID: merger}, "owner"); err != nil {
		t.Fatal(err)
	}
	// A merger now gets its own Agent (decision 0160). One registered before
	// still runs as the caller's Agent, and must still never get its steps.
	if _, err := r.s.db.Exec(`UPDATE sessions SET agent_id='alpha' WHERE id=?`, merger); err != nil {
		t.Fatal(err)
	}
	lead := r.leadOf()
	if err := r.s.SetSessionOffline(r.a, r.caller); err != nil {
		t.Fatal(err)
	}
	id := r.submitAs(r.caller, "feature/merger-agent", commitA)
	r.g.dispatchStepTasks(context.Background())
	if n := r.stepMessageCount(merger); n != 0 {
		t.Fatalf("the merger got %d caller step messages", n)
	}
	if _, err := r.accept(merger, id, commitA); err == nil || !strings.Contains(err.Error(), "owned by the caller") {
		t.Fatalf("merger report on accept = %v, want owned by the caller", err)
	}
	if _, err := r.s.ClaimStep(r.a, protocol.StepClaimRequest{SessionID: merger, ChangeID: id, StepRef: stepAccept, Commit: commitA}); err == nil {
		t.Fatal("the merger claimed the caller's accept")
	}
	// The agent has an online session (the merger), so nobody is woken: the
	// task goes to the lead once it waited past the stuck limit.
	r.clk.advance(13 * time.Hour)
	r.g.dispatchStepTasks(context.Background())
	var wakes int
	if err := r.s.db.QueryRow(`SELECT count(*) FROM messages WHERE idem_key LIKE 'delivery:agentwake:%'`).Scan(&wakes); err != nil || wakes != 0 {
		t.Fatalf("woke the agent while its merger session is online: %d, %v", wakes, err)
	}
	r.g.dispatchStepTasks(context.Background())
	if n := r.stepMessageCount(merger); n != 0 {
		t.Fatalf("the merger got %d caller step messages after the offer", n)
	}
	if _, err := r.accept(lead, id, commitA); err != nil {
		t.Fatalf("lead refused after the wake window: %v", err)
	}
}

// A caller that does its own steps reports each at once, so a project whose
// steps all belong to the caller sends no notice for a young step. The notice
// comes once the step has waited one reminder interval.
func TestCallerOnlyStepNoticeWaitsForTheReminderInterval(t *testing.T) {
	r := newCallerAgentRig(t)
	r.submitAs(r.caller, "feature/quiet", commitA)
	r.g.dispatchStepTasks(context.Background())
	if n := r.stepMessageCount(r.caller); n != 0 {
		t.Fatalf("a young caller step sent %d messages", n)
	}
	r.clk.advance(2*time.Hour + time.Minute)
	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTaskBatches()
	var n int
	if err := r.s.db.QueryRow(`SELECT count(DISTINCT message_id) FROM `+stepNoticesSQL+` WHERE session_id=?`, r.caller).Scan(&n); err != nil || n != 1 {
		t.Fatalf("a caller step that waited past the reminder interval sent %d messages, want 1 (%v)", n, err)
	}
}

// A session of the caller's agent that is online but owns another step of the
// change (here it is the project's merger) may not act on the caller's steps,
// yet the agent is not offline. The "no session of yours was online" wake must
// not be sent to it.
func TestCallerWakeNotSentWhileASessionOfTheAgentIsOnline(t *testing.T) {
	r := newCallerAgentRig(t)
	if err := r.s.SetSessionOffline(r.a, r.caller); err != nil {
		t.Fatal(err)
	}
	registerMerger(t, r.s.db, "demo", r.a, r.second)
	r.submitAs(r.caller, "feature/online-merger", commitA)
	r.clk.advance(13 * time.Hour)
	r.g.dispatchStepTasks(context.Background())
	var n int
	if err := r.s.db.QueryRow(`SELECT count(*) FROM messages WHERE idem_key LIKE 'delivery:agentwake:%'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("woke the agent while its session %s is online: %d wake messages, %v", r.second, n, err)
	}
}

// A session of the caller's agent that finished a node step of a change stays
// barred from the caller's steps of that change, although a finished step
// leaves no task behind: one session does not review and then accept.
func TestSessionThatFinishedNodeStepStaysBarredFromCallerSteps(t *testing.T) {
	r := newCallerAgentRig(t)
	if err := r.s.AddArchitect("nodeown", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetEdge(protocol.Edge{From: "nodeown", To: "demo", Kind: "reviews"}, "owner"); err != nil {
		t.Fatal(err)
	}
	q := r.workerSubmit("feature/finished-node-step", commitA)
	q.SessionID, q.Difficulty = r.caller, "hard"
	id := r.submit(r.a, q).Change.Change.ID
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: id, StepRef: stepAccept, Result: protocol.StepResultPass, Commit: commitA})
	node, err := r.s.UpsertSession(r.a, protocol.SessionInfo{Harness: "claude", NativeID: "nodeown", Repo: protocol.RepoInfo{Project: "nodeown"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.s.db.Exec(`UPDATE sessions SET agent_id='alpha' WHERE id=?`, node); err != nil {
		t.Fatal(err)
	}
	review := protocol.StepRef{Step: protocol.StepReview}
	acts := func() bool {
		t.Helper()
		ok, err := sessionActsForCaller(r.s.db, r.get(id).Change, protocol.StepRef{Step: protocol.StepTest}, node)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if acts() {
		t.Fatal("the node's session may act for the caller while its step is open")
	}
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: node, ChangeID: id, StepRef: review, Result: protocol.StepResultPass, Commit: commitA})
	var open int
	if err := r.s.db.QueryRow(`SELECT count(*) FROM delivery_step_tasks WHERE change_id=? AND step='review'`, id).Scan(&open); err != nil || open != 0 {
		t.Fatalf("a reported step kept %d tasks, %v", open, err)
	}
	if acts() {
		t.Fatal("the node's session may act for the caller after its step finished")
	}
}

// A pass that does not count (not independent enough) leaves the step without
// a task, as before: its reporter may report again, and nobody is notified.
func TestUncountedPassQueuesNoNewTask(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	if _, err := r.s.WriteSettings([]SettingsChange{{Key: "delivery.pipeline.review.independent", Level: "repo", Scope: "demo", Value: json.RawMessage(`"family"`)}}, "owner", "test"); err != nil {
		t.Fatal(err)
	}
	id := r.submit(r.a, protocol.ChangeSubmitRequest{SessionID: r.caller, Project: "demo", Branch: "agent-net/uncounted", HeadCommit: commitA, Difficulty: "hard",
		Origin: protocol.ChangeOrigin{Kind: protocol.OriginSession, SessionID: r.caller}}).Change.Change.ID
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: id, StepRef: protocol.StepRef{Step: protocol.StepReview},
		Result: protocol.StepResultPass, Commit: commitA, Fields: map[string]string{protocol.FieldFindingsOpen: "0"}})
	var tasks int
	if err := r.s.db.QueryRow(`SELECT count(*) FROM delivery_step_tasks WHERE change_id=? AND step='review'`, id).Scan(&tasks); err != nil || tasks != 0 {
		t.Fatalf("an uncounted pass left %d review tasks, %v", tasks, err)
	}
}

// BenchmarkCallerDispatch reports the statements in one steady dispatch pass.
func BenchmarkCallerDispatch(b *testing.B) {
	g := newGeneratedGateway(b, 60, 4000, liveOpenChanges, liveDoneChanges)
	gw := newGeneratedGatewayLink(b, g)
	gw.dispatchStepTasks(context.Background())
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		gw.dispatchStepTasks(context.Background())
	}
	b.StopTimer()
	count := statements(g.s, func() { gw.dispatchStepTasks(context.Background()) })
	b.ReportMetric(float64(count), "statements/pass")
}
