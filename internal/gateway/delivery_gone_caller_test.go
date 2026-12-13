package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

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

// A caller session that is gone hands its caller steps to the live lead of its
// agent, even when that lead holds another open step of the same change.
func TestGoneCallerStepsGoToItsAgentsLeadEvenWhenItOwnsAnotherStep(t *testing.T) {
	r, lead := goneCallerRig(t)
	// The lead owns the review as the alpha node, so it holds another open
	// step of the change and the old rule kept it from the caller's steps.
	if err := r.s.SetDeliveryOwner(protocol.DeliveryOwnerSetRequest{Project: "demo", Step: protocol.StepReview, Node: "alpha"}, "owner"); err != nil {
		t.Fatal(err)
	}
	q := r.workerSubmit("feature/gone-caller", commitA)
	q.SessionID, q.Difficulty = r.caller, "hard"
	id := r.submit(r.a, q).Change.Change.ID
	var reviewOwner string
	if err := r.s.db.QueryRow(`SELECT owner_node FROM delivery_step_tasks WHERE change_id=? AND step='review'`, id).Scan(&reviewOwner); err != nil {
		t.Fatalf("the lead has no open step of its own: %v", err)
	}
	if reviewOwner != "alpha" {
		t.Fatalf("review task owner = %q, want alpha", reviewOwner)
	}

	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTaskBatches()
	var acceptNotices int
	if err := r.s.db.QueryRow(`SELECT count(*) FROM `+stepNoticesSQL+` d WHERE d.session_id=? AND d.change_id=? AND d.step='accept' AND d.after_merge=0`, lead, id).Scan(&acceptNotices); err != nil {
		t.Fatal(err)
	}
	if acceptNotices == 0 {
		t.Fatal("the agent's live lead got no task for the gone caller's accept")
	}
	var body string
	if err := r.s.db.QueryRow(`SELECT m.body FROM `+stepNoticesSQL+` d JOIN messages m ON m.id=d.message_id WHERE d.session_id=? AND d.change_id=? AND d.step='accept' ORDER BY m.rowid LIMIT 1`, lead, id).Scan(&body); err != nil {
		t.Fatalf("no step task for %s: %v", id, err)
	}
	if !strings.Contains(body, id) {
		t.Fatalf("the lead's task does not name %s: %s", id, body)
	}

	if _, err := r.s.ClaimStep(r.a, protocol.StepClaimRequest{SessionID: lead, ChangeID: id, StepRef: stepAccept, Commit: commitA}); err != nil {
		t.Fatalf("the lead could not claim the caller's accept: %v", err)
	}
	res, err := r.accept(lead, id, commitA)
	if err != nil {
		t.Fatalf("the lead could not report the caller's accept: %v", err)
	}
	if res.Evidence.By != lead {
		t.Fatalf("accept evidence by %q, want the lead %q", res.Evidence.By, lead)
	}
}

// A delegate approval that the owner alone decides used to stop a gone
// caller's agent: only the exact caller session or the owner could close it.
// The session that stands for the gone caller may close, and still may not
// pass the approval.
func TestGoneCallerLeadClosesAnOwnerOnlyDeployApproval(t *testing.T) {
	r, lead := goneCallerRig(t)
	if _, err := r.s.WriteSettings([]SettingsChange{{Key: "delivery.deploy_rule", Level: "repo", Scope: "demo", Value: settingValue(`"ask"`)}}, "owner", "test"); err != nil {
		t.Fatal(err)
	}
	c := mergedChange(t, r.deliveryRig, "feature/gone-deploy", false)
	ref := protocol.StepRef{Step: protocol.StepApprove, For: protocol.StepDeploy, AfterMerge: true}
	// The caller was the repo's own agent, so delegateAgents leaves the caller
	// out and the approval has nobody but the owner.
	var delegates string
	if err := r.s.db.QueryRow(`SELECT delegates FROM delivery_step_tasks WHERE change_id=? AND step='approve' AND for_step='deploy' AND after_merge=1`, c.ID).Scan(&delegates); err != nil {
		t.Fatalf("no deploy approval task: %v", err)
	}
	if delegates != "[]" && delegates != "null" && delegates != "" {
		t.Fatalf("deploy approval delegates = %s, want none", delegates)
	}
	if _, err := r.s.ClaimStep(r.a, protocol.StepClaimRequest{SessionID: lead, ChangeID: c.ID, StepRef: ref, Commit: commitMerged}); err == nil {
		t.Fatal("the lead claimed an approval only the owner decides")
	}
	if _, err := r.report(r.a, protocol.StepReportRequest{SessionID: lead, ChangeID: c.ID, StepRef: ref, Result: protocol.StepResultPass, Commit: commitMerged}); err == nil || !strings.Contains(err.Error(), "owned by node /delegate") {
		t.Fatalf("the lead passed an owner-only deploy approval: %v", err)
	}

	res := r.mustReport(r.a, protocol.StepReportRequest{SessionID: lead, ChangeID: c.ID, StepRef: ref,
		Result: protocol.StepResultClose, Commit: commitMerged, Note: "the change is abandoned, nobody will deploy it"})
	if res.Change.Change.State != protocol.ChangeStopped {
		t.Fatalf("change state after the lead's close = %s", res.Change.Change.State)
	}
	if st := stepStatus(t, r.get(c.ID), ref); st.State != protocol.StepStateClosed || st.Evidence == nil || st.Evidence.By != lead {
		t.Fatalf("approval step after the close: %+v", st)
	}
	// The close ended the change, so nothing may deploy and no owner approval
	// is recorded.
	if st := stepStatus(t, r.get(c.ID), protocol.StepRef{Step: protocol.StepDeploy, AfterMerge: true}); st.State == protocol.StepStatePassed {
		t.Fatalf("the deploy step passed after a close: %+v", st)
	}
	var passed int
	if err := r.s.db.QueryRow(`SELECT count(*) FROM delivery_evidence WHERE change_id=? AND step='approve' AND result='pass'`, c.ID).Scan(&passed); err != nil || passed != 0 {
		t.Fatalf("approval passes after the close = %d, %v", passed, err)
	}
	var tasks int
	if err := r.s.db.QueryRow(`SELECT count(*) FROM delivery_step_tasks WHERE change_id=?`, c.ID).Scan(&tasks); err != nil || tasks != 0 {
		t.Fatalf("open step tasks after the close = %d, %v", tasks, err)
	}
}

// A repo lead of another agent, once the gone caller's steps are offered to
// it, gets them too even when it owns another open step of the change.
func TestGoneCallerStepsGoToARepoLeadThatOwnsAnotherStep(t *testing.T) {
	r := newCallerAgentRig(t)
	lead := r.leadOf()
	if err := r.s.SetDeliveryOwner(protocol.DeliveryOwnerSetRequest{Project: "demo", Step: protocol.StepReview, Node: "lead"}, "owner"); err != nil {
		t.Fatal(err)
	}
	caller := r.onlyOfflineSession("pi")
	q := r.workerSubmit("feature/gone-repo-lead", commitA)
	q.SessionID, q.Difficulty = caller, "hard"
	id := r.submit(r.a, q).Change.Change.ID
	var reviewOwner string
	if err := r.s.db.QueryRow(`SELECT owner_node FROM delivery_step_tasks WHERE change_id=? AND step='review'`, id).Scan(&reviewOwner); err != nil {
		t.Fatalf("the repo lead has no open step of its own: %v", err)
	}
	if reviewOwner != "lead" {
		t.Fatalf("review task owner = %q, want lead", reviewOwner)
	}
	// No session of the caller's agent can be woken, so the steps are offered
	// to the repo lead once they waited past the stuck limit.
	for _, s := range []string{r.caller, r.second} {
		if _, err := r.s.db.Exec(`UPDATE sessions SET wake_failed_at=?,wake_failed_reason='test' WHERE id=?`, r.clk.t.UnixNano(), s); err != nil {
			t.Fatal(err)
		}
	}
	r.clk.advance(13 * time.Hour)
	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTaskBatches()
	var acceptNotices int
	if err := r.s.db.QueryRow(`SELECT count(*) FROM `+stepNoticesSQL+` d WHERE d.session_id=? AND d.change_id=? AND d.step='accept'`, lead, id).Scan(&acceptNotices); err != nil {
		t.Fatal(err)
	}
	if acceptNotices == 0 {
		t.Fatal("the repo lead got no task for the gone caller's accept")
	}
	res, err := r.accept(lead, id, commitA)
	if err != nil {
		t.Fatalf("the repo lead could not report the caller's accept: %v", err)
	}
	if res.Evidence.By != lead {
		t.Fatalf("accept evidence by %q, want the repo lead %q", res.Evidence.By, lead)
	}
}

// A session that does not stand for the caller still cannot close the change,
// even when the caller is gone.
func TestGoneCallerCloseRefusedForAnotherAgent(t *testing.T) {
	r, _ := goneCallerRig(t)
	c := mergedChange(t, r.deliveryRig, "feature/gone-other", false)
	if err := r.s.AddArchitect("beta", "owner"); err != nil {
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
