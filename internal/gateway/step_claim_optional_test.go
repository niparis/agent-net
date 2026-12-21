package gateway

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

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
