package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

var stepReview = protocol.StepRef{Step: protocol.StepReview}

// reviewerRig is a caller-agent rig plus a CTO session and a peer session,
// which are not of the caller's agent.
type reviewerRig struct {
	*callerAgentRig
	cto, peer, change string
}

// optInReview makes the demo project ask for a clean review before merge.
// Review is off by default, so a test that names or reports one opts in.
func optInReview(t *testing.T, s *Store) {
	t.Helper()
	if _, err := s.WriteSettings([]SettingsChange{{Key: "delivery.pipeline.merge.requires", Level: "repo", Scope: "demo", Value: json.RawMessage(`["accept","review:findings_open=0","test:suite"]`)}}, "owner", "test"); err != nil {
		t.Fatal(err)
	}
}

func newReviewerRig(t *testing.T) *reviewerRig {
	t.Helper()
	r := &reviewerRig{callerAgentRig: newCallerAgentRig(t)}
	var err error
	if r.cto, err = r.s.RegisterCTOSession(r.a); err != nil {
		t.Fatal(err)
	}
	if err := r.s.AddNode("peer", "owner"); err != nil {
		t.Fatal(err)
	}
	r.peer = r.sessionOfAgent("claude", "peer", "peer")
	optInReview(t, r.s)
	q := r.workerSubmit("feature/reviewer", commitA)
	q.Difficulty = "hard"
	r.change = r.submit(r.a, q).Change.Change.ID
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: r.change, StepRef: stepAccept, Result: protocol.StepResultPass, Commit: commitA})
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: r.change, StepRef: protocol.StepRef{Step: protocol.StepTest}, Result: protocol.StepResultPass, Commit: commitA,
		Fields: map[string]string{protocol.FieldSuite: protocol.SuiteFull}})
	return r
}

func (r *reviewerRig) name(session, to string, ref protocol.StepRef) (protocol.StepClaimResult, error) {
	r.t.Helper()
	return deliveryCall[protocol.StepClaimResult](r.deliveryRig, r.a, protocol.FrameStepClaim,
		protocol.StepClaimRequest{SessionID: session, ChangeID: r.change, StepRef: ref, Commit: commitA, Reviewer: to})
}

// stepTasks lists the step task messages agent-net sent to a session, with
// their state, so a test can see what that session was told and whether it
// went out.
type stepTaskMessage struct{ body, state string }

func (r *reviewerRig) stepTasks(session string) []stepTaskMessage {
	r.t.Helper()
	rows, err := r.s.db.Query(`SELECT body,state FROM messages
		WHERE sender='agent-net' AND recipient=? AND idem_key GLOB 'step_*' ORDER BY rowid`, session)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var out []stepTaskMessage
	for rows.Next() {
		var m stepTaskMessage
		if err := rows.Scan(&m.body, &m.state); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		r.t.Fatal(err)
	}
	return out
}

// A step task claimed through a reviewer is claimed from the start, so the
// dispatch loop never hands it out. The reviewer must be told of its step, once.
func TestNamedReviewerGetsTheStepTask(t *testing.T) {
	r := newReviewerRig(t)
	if _, err := r.name(r.caller, r.cto, stepReview); err != nil {
		t.Fatalf("caller names the CTO: %v", err)
	}
	eventually(t, "the reviewer's step task is sent", func() bool {
		rows := r.stepTasks(r.cto)
		return len(rows) == 1 && rows[0].state == protocol.StateDispatched
	})
	body := r.stepTasks(r.cto)[0].body
	t.Logf("the reviewer's step task:\n%s", body)
	for _, want := range []string{"[agent-net step task]", "change: " + r.change, "step: review", "commit: " + commitA, "contract:"} {
		if !strings.Contains(body, want) {
			t.Fatalf("the reviewer's task does not contain %q:\n%s", want, body)
		}
	}
	// Naming the same reviewer again sends no second task: that session now
	// acts for the caller.
	if _, err := r.name(r.caller, r.cto, stepReview); err == nil {
		t.Fatal("naming the same reviewer again was accepted")
	}
	if rows := r.stepTasks(r.cto); len(rows) != 1 {
		t.Fatalf("naming the reviewer again left %d step tasks, want one", len(rows))
	}
}

func (r *reviewerRig) review(session string) (protocol.StepReportResult, error) {
	r.t.Helper()
	return r.report(r.a, protocol.StepReportRequest{SessionID: session, ChangeID: r.change, StepRef: stepReview, Result: protocol.StepResultPass, Commit: commitA,
		Fields: map[string]string{protocol.FieldFindingsOpen: "0"}})
}

func TestCallerNamesTheCTOAsReviewerAndTheCTOReports(t *testing.T) {
	r := newReviewerRig(t)
	if _, err := r.review(r.cto); err == nil || !strings.Contains(err.Error(), "owned by the caller") {
		t.Fatalf("unnamed CTO report = %v, want owned by the caller", err)
	}
	if _, err := r.name(r.caller, r.cto, stepReview); err != nil {
		t.Fatalf("caller names the CTO: %v", err)
	}
	res, err := r.review(r.cto)
	if err != nil {
		t.Fatalf("named CTO report: %v", err)
	}
	if res.Evidence.By != r.cto || res.Evidence.ReportedBy != "" {
		t.Fatalf("evidence by %q reported_by %q, want by the CTO session %q", res.Evidence.By, res.Evidence.ReportedBy, r.cto)
	}
}

func TestCallerNamesAPeerAsReviewerAndThePeerReports(t *testing.T) {
	r := newReviewerRig(t)
	if _, err := r.name(r.caller, r.peer, stepReview); err != nil {
		t.Fatalf("caller names the peer: %v", err)
	}
	res, err := r.review(r.peer)
	if err != nil {
		t.Fatalf("named peer report: %v", err)
	}
	if res.Evidence.By != r.peer {
		t.Fatalf("evidence by %q, want the peer session %q", res.Evidence.By, r.peer)
	}
}

func TestUnnamedSessionCannotReportAfterAnotherWasNamed(t *testing.T) {
	r := newReviewerRig(t)
	if _, err := r.name(r.caller, r.cto, stepReview); err != nil {
		t.Fatal(err)
	}
	if _, err := r.review(r.peer); err == nil || !strings.Contains(err.Error(), "owned by the caller") {
		t.Fatalf("unnamed peer report = %v, want owned by the caller", err)
	}
}

func TestNamedReviewerCannotReportAnotherStep(t *testing.T) {
	r := newReviewerRig(t)
	if _, err := r.name(r.caller, r.cto, stepReview); err != nil {
		t.Fatal(err)
	}
	if _, err := r.accept(r.cto, r.change, commitA); err == nil || !strings.Contains(err.Error(), "owned by the caller") {
		t.Fatalf("named reviewer reported accept = %v, want owned by the caller", err)
	}
}

func TestCallerCannotNameItselfOrItsOwnAgentAsReviewer(t *testing.T) {
	r := newReviewerRig(t)
	for _, to := range []string{r.caller, r.second} {
		if _, err := r.name(r.caller, to, stepReview); err == nil || !strings.Contains(err.Error(), "reviewer") {
			t.Fatalf("naming %s = %v, want a refusal that names the reviewer", to, err)
		}
	}
}

func TestOnlyTheCallerNamesAReviewer(t *testing.T) {
	r := newReviewerRig(t)
	if _, err := r.name(r.peer, r.peer, stepReview); err == nil {
		t.Fatal("a session that is not the caller named a reviewer")
	}
}

func TestReviewerNamingEndsWithTheRevision(t *testing.T) {
	r := newReviewerRig(t)
	if _, err := r.name(r.caller, r.cto, stepReview); err != nil {
		t.Fatal(err)
	}
	q := r.workerSubmit("feature/reviewer", commitB)
	q.SessionID = r.caller
	r.submit(r.a, q)
	if _, err := r.report(r.a, protocol.StepReportRequest{SessionID: r.cto, ChangeID: r.change, StepRef: stepReview, Result: protocol.StepResultPass, Commit: commitB,
		Fields: map[string]string{protocol.FieldFindingsOpen: "0"}}); err == nil || !strings.Contains(err.Error(), "owned by the caller") {
		t.Fatalf("report on a new revision = %v, want owned by the caller", err)
	}
}
