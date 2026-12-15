package gateway

import (
	"context"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// goneCallerRig makes agent alpha the lead of demo, starts a live lead
// session of alpha that runs in the alpha folder, and takes the caller's own
// session offline: a caller that no longer runs, with a live lead of the same
// agent.
func goneCallerRig(t *testing.T) (*callerAgentRig, string) {
	t.Helper()
	r := newCallerAgentRig(t)
	if _, err := r.s.db.Exec(`UPDATE repos SET lead_agent_id='alpha' WHERE id='demo'`); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{r.caller, r.second} {
		if err := r.s.SetSessionOffline(r.a, s); err != nil {
			t.Fatal(err)
		}
	}
	lead, err := r.s.UpsertSession(r.a, protocol.SessionInfo{Harness: "claude", NativeID: "lead", Repo: protocol.RepoInfo{Project: "alpha"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.s.db.Exec(`UPDATE sessions SET agent_id='alpha', online=1 WHERE id=?`, lead); err != nil {
		t.Fatal(err)
	}
	if err = r.s.keepLeadOfSessionTx(r.s.db, lead); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := r.s.db.QueryRow(`SELECT COALESCE(lead_session,'') FROM agents WHERE id='alpha'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != lead {
		t.Fatalf("alpha's lead session = %q, want %q", got, lead)
	}
	return r, lead
}

// The lead may close a gone caller's change while retaining its own review.
func TestGoneCallerLeadCannotAcceptWhileOwningReview(t *testing.T) {
	r, lead := goneCallerRig(t)
	if err := r.s.SetDeliveryOwner(protocol.DeliveryOwnerSetRequest{Project: "demo", Step: protocol.StepReview, Node: "alpha"}, "owner"); err != nil {
		t.Fatal(err)
	}
	q := r.workerSubmit("feature/gone-caller", commitA)
	q.SessionID, q.Difficulty = r.caller, "hard"
	id := r.submit(r.a, q).Change.Change.ID
	assertGoneCallerCannotAcceptButCanClose(t, r, lead, id)
}

func assertGoneCallerCannotAcceptButCanClose(t *testing.T, r *callerAgentRig, lead, id string) {
	t.Helper()
	if _, err := r.s.ClaimStep(r.a, protocol.StepClaimRequest{SessionID: lead, ChangeID: id, StepRef: stepAccept, Commit: commitA}); err == nil {
		t.Fatal("the review owner claimed the caller's accept")
	}
	if _, err := r.accept(lead, id, commitA); err == nil {
		t.Fatal("the review owner passed the caller's accept")
	}
	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTaskBatches()
	var notices int
	if err := r.s.db.QueryRow(`SELECT count(*) FROM `+stepNoticesSQL+` WHERE session_id=? AND change_id=? AND step='accept'`, lead, id).Scan(&notices); err != nil {
		t.Fatal(err)
	}
	if notices != 0 {
		t.Fatalf("accept notices for review owner = %d, want 0", notices)
	}
	res := r.mustReport(r.a, protocol.StepReportRequest{SessionID: lead, ChangeID: id, StepRef: stepAccept, Result: protocol.StepResultClose, Commit: commitA, Note: "abandoned"})
	if res.Change.Change.State != protocol.ChangeStopped {
		t.Fatalf("state after close = %s", res.Change.Change.State)
	}
}

func TestGoneCallerLeadGetsAcceptWithoutAnotherStep(t *testing.T) {
	r, lead := goneCallerRig(t)
	q := r.workerSubmit("feature/gone-free-lead", commitA)
	q.SessionID = r.caller
	id := r.submit(r.a, q).Change.Change.ID
	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTaskBatches()
	var notices int
	if err := r.s.db.QueryRow(`SELECT count(*) FROM `+stepNoticesSQL+` WHERE session_id=? AND change_id=? AND step='accept'`, lead, id).Scan(&notices); err != nil {
		t.Fatal(err)
	}
	if notices == 0 {
		t.Fatal("eligible lead got no accept task")
	}
	if _, err := r.s.ClaimStep(r.a, protocol.StepClaimRequest{SessionID: lead, ChangeID: id, StepRef: stepAccept, Commit: commitA}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.accept(lead, id, commitA); err != nil {
		t.Fatal(err)
	}
}

// A session that does not stand for the caller still cannot close the change,
// even when the caller is gone.
func TestGoneCallerCloseRefusedForAnotherAgent(t *testing.T) {
	r, _ := goneCallerRig(t)
	c := mergedChange(t, r.deliveryRig, "feature/gone-other", false)
	if err := r.s.AddNode("beta", "owner"); err != nil {
		t.Fatal(err)
	}
	other := r.sessionOfAgent("claude", "other", "beta")
	if _, err := r.report(r.a, protocol.StepReportRequest{SessionID: other, ChangeID: c.ID, StepRef: verifyRef,
		Result: protocol.StepResultClose, Commit: commitMerged, Note: "not mine"}); err == nil {
		t.Fatal("a session of another agent closed the gone caller's change")
	}
	if got := r.get(c.ID).Change.State; got != protocol.ChangeMerged {
		t.Fatalf("state after the refused close = %s", got)
	}
}
