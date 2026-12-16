package gateway

import (
	"context"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A report needs no claim, so a step task must not ask for two calls.
func TestStepTaskAsksForClaimOnlyForLongWorkOrAReviewer(t *testing.T) {
	r := newCallerAgentRig(t)
	r.submitAs(r.caller, "feature/task-text", commitA)
	r.g.dispatchStepTasks(context.Background())
	var body string
	if err := r.s.db.QueryRow(`SELECT m.body FROM ` + stepNoticesSQL + ` d JOIN messages m ON m.id=d.message_id`).Scan(&body); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"agent_step_report", "needs no claim", "agent_step_claim only before long work", "name a reviewer"} {
		if !strings.Contains(body, want) {
			t.Fatalf("step task does not say %q:\n%s", want, body)
		}
	}
}

func TestStepReportWithoutClaimRecordsTheResultAndTakesTheStep(t *testing.T) {
	r := newCallerAgentRig(t)
	id := r.submitAs(r.caller, "feature/unclaimed", commitA)
	res, err := r.accept(r.second, id, commitA)
	if err != nil {
		t.Fatal(err)
	}
	if res.Evidence.By != r.second || res.Evidence.Result != protocol.StepResultPass {
		t.Fatalf("evidence = %q by %q, want a pass by %q", res.Evidence.Result, res.Evidence.By, r.second)
	}
	if owner := r.taskOwner(id, stepAccept); owner != "" {
		t.Fatalf("accept task is still open for %q", owner)
	}
}

func TestStepReportRefusedWhileAnotherSessionHoldsTheClaim(t *testing.T) {
	r := newCallerAgentRig(t)
	id := r.submitAs(r.caller, "feature/held", commitA)
	if _, err := r.s.ClaimStep(r.a, protocol.StepClaimRequest{SessionID: r.second, ChangeID: id, StepRef: stepAccept, Commit: commitA}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.accept(r.caller, id, commitA); err == nil || !strings.Contains(err.Error(), "is owned by") {
		t.Fatalf("report over another session's claim = %v, want refused", err)
	}
	if view := r.get(id); len(view.Evidence) != 0 {
		t.Fatalf("refused report left evidence: %+v", view.Evidence)
	}
}
