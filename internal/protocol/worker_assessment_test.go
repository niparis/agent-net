package protocol

import (
	"testing"
)

func TestWorkerLevel(t *testing.T) {
	for _, tc := range []struct {
		name string
		a    *WorkerAssessment
		want string
	}{
		{"missing", nil, "normal"},
		{"judge label", &WorkerAssessment{Label: "trivial", PickerLabel: "trivial"}, "trivial"},
		{"failed", &WorkerAssessment{Label: "normal", Error: "judge failed"}, "normal"},
		{"low confidence", &WorkerAssessment{Label: "hard", Confidence: "low"}, "normal"},
		{"empty label", &WorkerAssessment{}, "normal"},
		{"unknown label", &WorkerAssessment{Label: "huge"}, "normal"},
	} {
		if got := WorkerLevel(tc.a); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestWorkerOwnerLine(t *testing.T) {
	ok := &WorkerAssessment{Reasoning: 2, Scope: 1, Coupling: 2, Uncertainty: 2, Verification: 2, Risk: 1, D: 1.75, Label: "simple", Confidence: "high"}
	if got := WorkerOwnerLine(ok, "gpt-6-luna:xhigh"); got != "Tell your user: worker on gpt-6-luna:xhigh, difficulty simple (D 1.75; R2 S1 C2 U2 V2 K1)." {
		t.Errorf("judged: %q", got)
	}
	failed := &WorkerAssessment{Label: "normal", Error: "the judge timed out after 30s"}
	if got := WorkerOwnerLine(failed, "m"); got != "Tell your user: worker on m, difficulty normal (no assessment: the judge timed out after 30s)." {
		t.Errorf("failed: %q", got)
	}
	low := *ok
	low.Confidence = "low"
	if got := WorkerOwnerLine(&low, "m"); got != "Tell your user: worker on m, difficulty normal (the judge said simple, D 1.75, with low confidence)." {
		t.Errorf("low confidence: %q", got)
	}
	if got := WorkerOwnerLine(nil, "m"); got != "" {
		t.Errorf("continued worker: %q", got)
	}
}
