package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// mergerCallerRig is the repo "demo" with a lead session, a merger that tests
// and merges, and one change whose caller is that merger, as when the merger
// started the worker that wrote it.
type mergerCallerRig struct {
	*reviewerRig
	lead, merger string
}

func newMergerCallerRig(t *testing.T) *mergerCallerRig {
	t.Helper()
	r := &mergerCallerRig{reviewerRig: &reviewerRig{callerAgentRig: newCallerAgentRig(t)}}
	for _, agent := range []string{"demo-lead", "chief"} {
		if err := r.s.AddArchitect(agent, "owner"); err != nil {
			t.Fatal(err)
		}
	}
	r.lead = r.sessionOfAgent("claude", "lead", "demo-lead")
	r.chief = r.sessionOfAgent("claude", "chief", "chief")
	r.merger = r.sessionOfAgent("claude", "merger", "")
	if err := r.s.SetMerger(protocol.MergerSetRequest{Project: "demo", NodeID: r.a, SessionID: r.merger}, "owner"); err != nil {
		t.Fatal(err)
	}
	// Set after the merger registers: until then it may be picked as lead. The
	// moves above may also have stood the lead session down under another Agent.
	for _, q := range []string{
		`UPDATE repos SET lead_agent_id='demo-lead' WHERE id='demo'`,
		`UPDATE agents SET lead_session=CASE WHEN id='demo-lead' THEN '` + r.lead + `' END WHERE id='demo-lead' OR lead_session='` + r.lead + `'`,
		`UPDATE sessions SET stood_down='' WHERE id='` + r.lead + `'`,
	} {
		if _, err := r.s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []string{"test", "merge"} {
		if err := r.s.SetDeliveryOwner(protocol.DeliveryOwnerSetRequest{Project: "demo", Step: step, Node: "@merger"}, "owner"); err != nil {
			t.Fatal(err)
		}
	}
	// A hard change requires a review.
	q := r.workerSubmit("feature/faster-tests", commitA)
	q.SessionID, q.Difficulty = r.merger, "hard"
	r.change = r.submit(r.a, q).Change.Change.ID
	return r
}

// stepBodies is every step task sent to the session.
func (r *mergerCallerRig) stepBodies(session string) string {
	r.t.Helper()
	var body string
	if err := r.s.db.QueryRow(`SELECT COALESCE(group_concat(body,char(10)),'') FROM messages
		WHERE recipient=? AND sender='agent-net' AND body LIKE '[agent-net step task%'`, session).Scan(&body); err != nil {
		r.t.Fatal(err)
	}
	return body
}

func (r *mergerCallerRig) passed(ref protocol.StepRef) bool {
	r.t.Helper()
	for _, st := range r.get(r.change).Steps {
		if st.StepRef == ref {
			return st.State == protocol.StepStatePassed
		}
	}
	return false
}

func TestMergerCannotAcceptItsOwnWorkersChange(t *testing.T) {
	r := newMergerCallerRig(t)
	if _, err := r.accept(r.merger, r.change, commitA); err == nil || !strings.Contains(err.Error(), "merger's lead") {
		t.Fatalf("merger accept = %v, want a refusal that names the lead", err)
	}
	if r.passed(stepAccept) {
		t.Fatal("the merger's report passed accept")
	}
}

func TestMergerCallerWithQuotedSessionID(t *testing.T) {
	r := newMergerCallerRig(t)
	id := `merger'"\; DROP TABLE sessions;--`
	if _, err := r.s.db.Exec(`UPDATE sessions SET id=? WHERE id=?`, id, r.merger); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.Exec(`UPDATE repos SET merger_session=? WHERE id='demo'`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.Exec(`UPDATE delivery_changes SET caller=? WHERE id=?`, id, r.change); err != nil {
		t.Fatal(err)
	}
	r.g.dispatchStepTasks(context.Background())
	if _, err := r.s.unownedCallerTasks(r.s.now().Unix()); err != nil {
		t.Fatalf("unowned tasks: %v", err)
	}
	if _, err := r.s.dueNudgeSessions(time.Hour); err != nil {
		t.Fatalf("due nudges: %v", err)
	}
	r.g.checkStuckStepTasks(context.Background(), time.Hour)
	if _, err := r.accept(r.lead, r.change, commitA); err != nil {
		t.Fatalf("lead accept: %v", err)
	}
}

func TestOfflineMergerLeadUsesItsOtherLiveSession(t *testing.T) {
	r := newMergerCallerRig(t)
	second := r.sessionOfAgent("claude", "lead-second", "demo-lead")
	if err := r.s.SetSessionOffline(r.a, r.lead); err != nil {
		t.Fatal(err)
	}
	r.g.dispatchStepTasks(context.Background())
	if body := r.stepBodies(second); !strings.Contains(body, r.change) {
		t.Fatalf("second lead session got no task: %q", body)
	}
	c := r.get(r.change).Change
	acts, err := sessionActsForCaller(r.s.db, c, stepAccept, second)
	if err != nil || !acts {
		t.Fatalf("second lead session acts = %v, %v", acts, err)
	}
	tasks, err := r.s.unownedCallerTasks(r.s.now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		if task.changeID == r.change && task.ref == stepAccept {
			t.Fatal("accept marked unowned despite live lead session")
		}
	}
}

func TestMergerLeadWithQuotedSessionIDGetsTask(t *testing.T) {
	r := newMergerCallerRig(t)
	id := `lead'"\; DROP TABLE sessions;--`
	if _, err := r.s.db.Exec(`UPDATE sessions SET id=? WHERE id=?`, id, r.lead); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.Exec(`UPDATE agents SET lead_session=? WHERE id='demo-lead'`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.Exec(`UPDATE delivery_step_tasks SET notices='{}' WHERE change_id=?`, r.change); err != nil {
		t.Fatal(err)
	}
	r.g.dispatchStepTasks(context.Background())
	body := r.stepBodies(id)
	if !strings.Contains(body, r.change) {
		t.Fatalf("quoted lead got no task: %q", body)
	}
	t.Logf("frame: lead receives the task\n%s", body)
}

func TestMergerCallerOtherStepsStayWithMerger(t *testing.T) {
	r := newMergerCallerRig(t)
	for _, step := range []string{protocol.StepVerify, protocol.StepRelease} {
		h, err := resolveCallerHolder(r.s.db, r.merger, step)
		if err != nil || h.session != r.merger || h.byParent {
			t.Fatalf("%s holder = %+v, %v", step, h, err)
		}
	}
}

func TestMergerCallerResolutionInTransaction(t *testing.T) {
	r := newMergerCallerRig(t)
	c := r.get(r.change).Change
	tx, err := r.s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	h, err := resolveCallerHolder(tx, r.merger, protocol.StepAccept)
	if err != nil || !h.byParent || h.session != r.lead {
		t.Fatalf("holder = %+v, %v", h, err)
	}
	acts, err := sessionActsForCaller(tx, c, stepAccept, r.lead)
	if err != nil || !acts {
		t.Fatalf("lead acts = %v, %v", acts, err)
	}
}

func TestUnledMergerFallbackAcrossCallerPaths(t *testing.T) {
	r := newMergerCallerRig(t)
	if _, err := r.s.db.Exec(`UPDATE agents SET lead_session=NULL WHERE id='demo-lead'`); err != nil {
		t.Fatal(err)
	}
	if err := stateSet(r.s.db, chiefSessionKey, r.chief, 0); err != nil {
		t.Fatal(err)
	}
	c := r.get(r.change).Change
	h, err := resolveCallerHolder(r.s.db, r.merger, protocol.StepAccept)
	if err != nil || !h.byParent || h.session != "" {
		t.Fatalf("holder = %+v, %v", h, err)
	}
	acts, err := sessionActsForCaller(r.s.db, c, stepAccept, r.merger)
	if err != nil || acts {
		t.Fatalf("merger acts = %v, %v", acts, err)
	}
	if err := callerStepRefusal(r.s.db, c, stepAccept); err == nil || !strings.Contains(err.Error(), "merger's lead") {
		t.Fatalf("refusal = %v", err)
	}
	for _, step := range r.get(r.change).Steps {
		if step.StepRef == stepAccept && !strings.Contains(step.Note, "no project lead") {
			t.Fatalf("accept note = %q", step.Note)
		}
	}
	r.clk.advance(13 * time.Hour)
	due, err := r.s.dueNudgeSessions(12 * time.Hour)
	if err != nil || !due[r.chief] || due[r.merger] {
		t.Fatalf("due sessions = %v, %v", due, err)
	}
	tasks, err := r.s.unownedCallerTasks(r.s.now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, task := range tasks {
		if task.changeID == r.change && task.ref == stepAccept {
			found = true
			if task.caller != "" || task.ownerKey != "" {
				t.Fatalf("unowned task = %+v", task)
			}
		}
	}
	if !found {
		t.Fatal("unled accept not found")
	}
	r.g.escalateCallerSteps(context.Background(), 12*time.Hour)
	r.g.checkStuckStepTasks(context.Background(), 12*time.Hour)
	var recipient string
	if err := r.s.db.QueryRow(`SELECT recipient FROM messages WHERE idem_key LIKE 'delivery:stuck:' || ? || ':%:accept:%'`, r.change).Scan(&recipient); err != nil || recipient != r.chief {
		t.Fatalf("stuck notice = %q, %v", recipient, err)
	}
}

func TestLeadGetsTheMergersAcceptTaskAndReviewsTheChange(t *testing.T) {
	r := newMergerCallerRig(t)
	r.g.dispatchStepTasks(context.Background())
	if body := r.stepBodies(r.lead); !strings.Contains(body, r.change) {
		t.Fatalf("the lead got no accept task for %s: %q", r.change, body)
	}
	if body := r.stepBodies(r.merger); strings.Contains(body, "step: accept") {
		t.Fatalf("the merger got the accept task: %q", body)
	}
	if _, err := r.accept(r.lead, r.change, commitA); err != nil {
		t.Fatalf("lead accept: %v", err)
	}
	if !r.passed(stepAccept) {
		t.Fatal("the lead's pass did not count")
	}
	// Test and merge stay with the merger.
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.merger, ChangeID: r.change, StepRef: protocol.StepRef{Step: protocol.StepTest},
		Result: protocol.StepResultPass, Commit: commitA, Fields: map[string]string{protocol.FieldSuite: protocol.SuiteFull}})
	if _, err := r.review(r.merger); err == nil {
		t.Fatal("the merger reviewed its own worker's change")
	}
	if _, err := r.review(r.lead); err != nil {
		t.Fatalf("lead review: %v", err)
	}
}

func TestLeadsFailedAcceptReturnsToTheMerger(t *testing.T) {
	r := newMergerCallerRig(t)
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.lead, ChangeID: r.change, StepRef: stepAccept, Result: protocol.StepResultFail, Commit: commitA, Note: "the slow test is gone, not faster"})
	var n int
	if err := r.s.db.QueryRow(`SELECT count(*) FROM messages WHERE recipient=? AND body LIKE '%the slow test is gone%'`, r.merger).Scan(&n); err != nil || n != 1 {
		t.Fatalf("the merger got %d notices of the failed accept, %v", n, err)
	}
	if caller := r.get(r.change).Change.Caller; caller != r.merger {
		t.Fatalf("caller is %s, want the merger %s", caller, r.merger)
	}
}

func TestOtherCallersStillAcceptTheirOwnChange(t *testing.T) {
	r := newMergerCallerRig(t)
	other := r.submitAs(r.caller, "feature/other", commitB)
	if _, err := r.accept(r.lead, other, commitB); err == nil {
		t.Fatal("the lead accepted a change that is not the merger's")
	}
	if _, err := r.accept(r.caller, other, commitB); err != nil {
		t.Fatalf("caller accept: %v", err)
	}
}

func TestOfflineLeadIsWokenForTheMergersAccept(t *testing.T) {
	r := newMergerCallerRig(t)
	if err := r.s.SetSessionOffline(r.a, r.lead); err != nil {
		t.Fatal(err)
	}
	// Submitted with the lead already gone, so no earlier message holds the step.
	q := r.workerSubmit("feature/faster-tests-2", commitB)
	q.SessionID = r.merger
	id := r.submit(r.a, q).Change.Change.ID
	r.g.dispatchStepTasks(context.Background())
	if got := r.waitWake(); got != r.lead {
		t.Fatalf("woke %s, want the lead %s", got, r.lead)
	}
	var note string
	for _, st := range r.get(id).Steps {
		if st.StepRef == stepAccept {
			note = st.Note
		}
	}
	if !strings.Contains(note, "waiting for lead (offline)") {
		t.Fatalf("accept note %q does not say that the lead is offline", note)
	}
}

// The merger has handed the step to its lead. It does not choose who reports
// it, whether or not the lead is live.
func TestMergerNamesNoReviewerForItsOwnWorkersChange(t *testing.T) {
	r := newMergerCallerRig(t)
	for _, lead := range []string{"live", "offline"} {
		if lead == "offline" {
			if err := r.s.SetSessionOffline(r.a, r.lead); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := r.name(r.merger, r.chief, stepAccept); err == nil || !strings.Contains(err.Error(), "merger's lead") {
			t.Fatalf("with the lead %s, naming the chief = %v, want a refusal that names the lead", lead, err)
		}
	}
}

// offlineAgyLead makes the lead an Antigravity session that is not running.
func (r *mergerCallerRig) offlineAgyLead() {
	r.t.Helper()
	if _, err := r.s.db.Exec(`UPDATE sessions SET harness='agy' WHERE id=?`, r.lead); err != nil {
		r.t.Fatal(err)
	}
	if err := r.s.SetSessionOffline(r.a, r.lead); err != nil {
		r.t.Fatal(err)
	}
}

func TestReadyStepWakesAnAgyLeadWithAutonomyWake(t *testing.T) {
	r := newMergerCallerRig(t)
	if err := r.s.SetNodeSetting("demo", protocol.SettingAutonomy, protocol.AutonomyWake, "owner"); err != nil {
		t.Fatal(err)
	}
	r.offlineAgyLead()
	q := r.workerSubmit("feature/faster-tests-2", commitB)
	q.SessionID = r.merger
	r.submit(r.a, q)
	r.g.dispatchStepTasks(context.Background())
	if got := r.waitWake(); got != r.lead {
		t.Fatalf("woke %s, want the agy lead %s", got, r.lead)
	}
}

// Without autonomy wake, the notices of a stuck step still wake the lead, as
// they wake a Codex one.
func TestStuckStepNoticeWakesAnAgyLead(t *testing.T) {
	for name, check := range map[string]func(*Gateway, context.Context, time.Duration){
		"stuck notice":  (*Gateway).checkStuckStepTasks,
		"waiting steps": (*Gateway).escalateCallerSteps,
	} {
		t.Run(name, func(t *testing.T) {
			r := newMergerCallerRig(t)
			r.offlineAgyLead()
			r.clk.advance(13 * time.Hour)
			check(r.g, context.Background(), 12*time.Hour)
			if got := r.waitWake(); got != r.lead {
				t.Fatalf("woke %s, want the agy lead %s", got, r.lead)
			}
		})
	}
}

// Resuming agy opens a pane, so only delivery steps ask for it.
func TestPlainMessageDoesNotWakeAnAgySession(t *testing.T) {
	r := newMergerCallerRig(t)
	r.offlineAgyLead()
	a, ok, err := r.s.Agent(r.lead)
	if err != nil || !ok {
		t.Fatalf("lead: %v, %v", ok, err)
	}
	m := protocol.Message{ID: protocol.NewID("m"), From: r.merger, To: r.lead, State: protocol.StateStored, ExpiresAt: r.s.now().Add(time.Hour)}
	if r.g.wakeForMessage(context.Background(), a, m) {
		t.Fatal("a peer message woke an agy session")
	}
}

// With no lead above the merger nobody holds accept. The stuck notice goes to
// the chief of staff, else the CTO, and never to the merger.
func TestStuckStepOfAMergerWithNoLeadGoesToTheTopNotTheMerger(t *testing.T) {
	for _, top := range []string{"chief", "cto"} {
		t.Run(top, func(t *testing.T) {
			r := newMergerCallerRig(t)
			if _, err := r.s.db.Exec(`UPDATE agents SET lead_session=NULL WHERE id='demo-lead'`); err != nil {
				t.Fatal(err)
			}
			cto := ctoSession(t, r.s, r.a)
			want := cto
			if top == "chief" {
				want = r.chief
				if err := stateSet(r.s.db, chiefSessionKey, r.chief, 0); err != nil {
					t.Fatal(err)
				}
			}
			r.clk.advance(13 * time.Hour)
			r.g.checkStuckStepTasks(context.Background(), 12*time.Hour)
			var to string
			if err := r.s.db.QueryRow(`SELECT COALESCE(group_concat(recipient),'') FROM messages
				WHERE idem_key LIKE 'delivery:stuck:' || ? || ':%:accept:%'`, r.change).Scan(&to); err != nil {
				t.Fatal(err)
			}
			if to != want {
				t.Fatalf("stuck accept notice went to %q, want the %s %s (merger %s)", to, top, want, r.merger)
			}
			for _, st := range r.get(r.change).Steps {
				if st.StepRef == stepAccept && !strings.Contains(st.Note, "no project lead") {
					t.Fatalf("accept note %q does not say that there is no lead", st.Note)
				}
			}
		})
	}
}
