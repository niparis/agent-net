package protocol

import (
	"reflect"
	"testing"
)

func TestCursorWorkerHarness(t *testing.T) {
	if !HarnessKnown("cursor") {
		t.Error("cursor is not a known harness name")
	}
	if !WorkerHarnessSupported("cursor") {
		t.Error("cursor must be startable as a worker")
	}
	if !HarnessListsModels("cursor") {
		t.Error("cursor must report its live model list")
	}
}

func TestCursorWorkerSubscriptionAndProvider(t *testing.T) {
	if got := QuotaProviderForHarness("cursor"); got != "cursor" {
		t.Errorf("QuotaProviderForHarness(cursor) = %q, want cursor", got)
	}
	if got := QuotaProviderForStart("cursor", "claude-sonnet-5"); got != "cursor" {
		t.Errorf("QuotaProviderForStart(cursor, claude-sonnet-5) = %q, want cursor", got)
	}
	if got := ProfileProvider("cursor", "claude-sonnet-5"); got != "cursor" {
		t.Errorf("ProfileProvider(cursor, claude-sonnet-5) = %q, want cursor", got)
	}
	if got := ProfileProvider("cursor", "auto"); got != "cursor" {
		t.Errorf("ProfileProvider(cursor, auto) = %q, want cursor", got)
	}
	if !SubscriptionProvider("cursor", "auto", nil) {
		t.Error("cursor auto must be treated as a subscription provider")
	}
	if !SubscriptionProvider("cursor", "claude-sonnet-5", nil) {
		t.Error("cursor claude-sonnet-5 must be treated as a subscription provider")
	}
}

func TestCursorWorkerFloorRefusesBelow50(t *testing.T) {
	floors := WorkerFloors{
		Floors: map[string]int{
			"agy":       2,
			"anthropic": 20,
			"openai":    20,
			"cursor":    50,
		},
	}

	// included_usage at 60% used (40% left < 50% floor), auto_usage at 28% used (72% left).
	qUnder := &Quotas{
		Providers: []QuotaProvider{
			{
				Provider: "cursor",
				Windows: []QuotaWindow{
					{ID: "included_usage", Kind: "weekly", PercentUsed: 60},
					{ID: "auto_usage", Kind: "weekly", PercentUsed: 28},
				},
			},
		},
	}
	under, note, noReading := CheckWorkerFloor(qUnder, floors, "cursor", "claude-sonnet-5")
	if !under || noReading {
		t.Fatalf("CheckWorkerFloor = (under=%v, note=%q, noReading=%v), want under=true", under, note, noReading)
	}
	want := "cursor has 40% left in its included_usage window, under your 50% worker floor"
	if note != want {
		t.Errorf("note = %q, want %q", note, want)
	}

	// Both windows above the 50% floor (28% used = 72% left).
	qAbove := &Quotas{
		Providers: []QuotaProvider{
			{
				Provider: "cursor",
				Windows: []QuotaWindow{
					{ID: "included_usage", Kind: "weekly", PercentUsed: 28},
					{ID: "auto_usage", Kind: "weekly", PercentUsed: 20},
				},
			},
		},
	}
	under, note, noReading = CheckWorkerFloor(qAbove, floors, "cursor", "claude-sonnet-5")
	if under || noReading || note != "" {
		t.Fatalf("CheckWorkerFloor above floor = (under=%v, note=%q, noReading=%v), want allowed", under, note, noReading)
	}
}

func TestCursorModelSelectionArguments(t *testing.T) {
	args, err := ParseModelSelection("cursor", "", "composer-2.5", "").Arguments(nil)
	if err != nil {
		t.Fatalf("Arguments: %v", err)
	}
	want := []string{"--model", "composer-2.5"}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args = %v, want %v", args, want)
	}
	empty, err := ParseModelSelection("cursor", "", "", "").Arguments(nil)
	if err != nil {
		t.Fatalf("empty Arguments: %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("empty args = %v, want empty", empty)
	}
}
