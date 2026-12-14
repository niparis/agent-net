package protocol

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestWorkerHandbackFilesRoundTrip(t *testing.T) {
	want := WorkerHandbackRequest{Report: "done", Files: []string{"/work/report.txt", "/work/image.png"}}
	b, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var got WorkerHandbackRequest
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip = %+v, want %+v", got, want)
	}
	if !strings.Contains(string(b), `"files":[`) {
		t.Fatalf("files missing from JSON: %s", b)
	}
}

func TestHandbackCompleteDefaultsToTrue(t *testing.T) {
	if !(WorkerHandbackRequest{Report: "done"}).IsComplete() {
		t.Error("a hand-back with no complete field must count as complete")
	}
	partial := false
	if (WorkerHandbackRequest{Report: "part", Complete: &partial}).IsComplete() {
		t.Error("complete false was ignored")
	}
	done := true
	if !(WorkerHandbackRequest{Report: "done", Complete: &done}).IsComplete() {
		t.Error("complete true was ignored")
	}
}

func TestWorkerOutcome(t *testing.T) {
	yes, no := true, false
	for _, c := range []struct {
		reason, status string
		complete       *bool
		want           string
	}{
		{StopHandback, StatusDone, nil, OutcomeComplete},
		{StopHandback, StatusDone, &yes, OutcomeComplete},
		{StopHandback, StatusDone, &no, OutcomePartial},
		{StopHandback, StatusBlocked, nil, OutcomeFailed},
		{StopHandback, StatusFailed, nil, OutcomeFailed},
		{StopHandback, "", nil, OutcomeComplete}, // an older daemon sends no status
		{StopIdle, "", nil, OutcomeTimedOut},
		{StopIdle, StatusTimedOut, nil, OutcomeTimedOut},
		{StopMaxAge, "", nil, OutcomeTimedOut},
		{StopMaxAge, StatusTimedOut, nil, OutcomeTimedOut},
		// A stop is not the model's fault: a stop on request, a worker lost
		// at a daemon restart, an owner that went away, and a start that
		// never ran the model are neither success nor failure.
		{StopRequested, "", nil, OutcomeStopped},
		{StopRequested, StatusStopped, nil, OutcomeStopped},
		{StopLost, "", nil, OutcomeInfra},
		// The daemon's notice for a lost run says failed to its owner. That
		// is the run's fate, not the model's: it is still neutral.
		{StopLost, StatusFailed, nil, OutcomeInfra},
		{StopOwnerGone, "", nil, OutcomeStopped},
		{StopStartFails, "", nil, OutcomeInfra},
		{StopExited, "", nil, OutcomeFailed},
		{StopRunFailed, "", nil, OutcomeFailed},
		{StopModelFails, "", nil, OutcomeFailed},
	} {
		if got := WorkerOutcome(c.reason, c.status, c.complete); got != c.want {
			t.Errorf("%s/%s/%v: %q, want %q", c.reason, c.status, c.complete, got, c.want)
		}
	}
}

func TestHarnessCanResume(t *testing.T) {
	for _, h := range []string{"opencode", "claude", "codex"} {
		if !HarnessCanResume(h) {
			t.Errorf("%s cannot resume", h)
		}
	}
	if HarnessCanResume("pi") {
		t.Error("Pi cannot open an existing session")
	}
}

func TestWorkerBriefsTellWorkersToSetComplete(t *testing.T) {
	for name, brief := range map[string]string{"worker": WorkerPreamble, "codex": WorkerPreambleCodex} {
		low := strings.ToLower(brief)
		if !strings.Contains(low, "complete") {
			t.Errorf("the %s brief does not mention complete", name)
		}
	}
	if !strings.Contains(WorkerPreamble, "complete: false") {
		t.Error("the worker brief does not say complete: false for partial work")
	}
	if !strings.Contains(WorkerPreambleCodex, "complete: yes") || !strings.Contains(WorkerPreambleCodex, "complete: no") {
		t.Error("the Codex brief does not ask for complete: yes or complete: no")
	}
}

func TestWorkerOutcomeInfrastructure(t *testing.T) {
	for _, tc := range []struct{ reason, detail, want string }{
		{StopModelFails, "HTTP 429", "infra"}, {StopModelFails, "RESOURCE_EXHAUSTED", "infra"},
		{StopModelFails, "Individual quota reached", "infra"}, {StopModelFails, "rate limit exceeded", "infra"}, {StopModelFails, "rate_limit", "infra"}, {StopModelFails, "too many requests", "infra"}, {StopModelFails, "status 429", "infra"}, {StopModelFails, "not logged in", "infra"},
		{StopModelFails, "The Codex turn failed: Selected model is at capacity. Please try a different model.", "infra"},
		{StopModelFails, "Anthropic is overloaded", "infra"},
		{StopModelFails, "Timed out waiting for response headers", "infra"}, {StopRunFailed, "provider timeout", "infra"}, {StopModelFails, "HTTP 503", "infra"},
		{StopLost, "", "infra"}, {StopStartFails, "missing Go toolchain", "infra"},
		{StopModelFails, "model crashed", OutcomeFailed}, {StopExited, "", OutcomeFailed},
	} {
		if got := WorkerOutcomeDetail(tc.reason, "", nil, tc.detail); got != tc.want {
			t.Errorf("%s %q: got %s want %s", tc.reason, tc.detail, got, tc.want)
		}
	}
}
