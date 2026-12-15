package protocol

import (
	"strings"
	"testing"
)

func TestNodeRulesAreTheNetworkDefaultsWithValidOverrides(t *testing.T) {
	want := NodeRules{TestsBeforeMerge: TestsSuite, WorkerSandbox: WorkersSandboxed}
	if got := DefaultNodeRules(); got != want {
		t.Fatalf("defaults = %+v, want %+v", got, want)
	}
	got := NodeRulesFor(map[string]string{SettingTestsBeforeMerge: TestsSuiteNewTests, SettingWorkerSandbox: "nonsense"})
	if got.TestsBeforeMerge != TestsSuiteNewTests || got.WorkerSandbox != WorkersSandboxed {
		t.Fatalf("overrides = %+v", got)
	}
}

func TestValidateNodeSetting(t *testing.T) {
	if err := ValidateNodeSetting(SettingTestsBeforeMerge, TestsSuite); err != nil {
		t.Fatalf("valid setting refused: %v", err)
	}
	if err := ValidateNodeSetting(SettingTestsBeforeMerge, "sometimes"); err == nil {
		t.Fatal("an invalid value was accepted")
	}
	if err := ValidateNodeSetting("nonsense", "x"); err == nil {
		t.Fatal("an unknown setting was accepted")
	}
}

// A worker's brief carries the owner's charter text only. The worker hands
// back; it does not merge, so no node rule is repeated there.
func TestCharterBriefIsTheOwnersTextOnly(t *testing.T) {
	n := Node{Name: "app", Kind: "component", Charter: Charter{Purpose: "Sells things."},
		Settings: map[string]string{SettingTestsBeforeMerge: TestsOptional}}
	if got, want := CharterBrief(n), "Charter of app\npurpose: Sells things."; got != want {
		t.Fatalf("brief = %q, want %q", got, want)
	}
	bare := Node{Name: "bare", Settings: map[string]string{SettingTestsBeforeMerge: TestsOptional}}
	if got := CharterBrief(bare); got != "" {
		t.Fatalf("a node with settings and no charter got a brief: %q", got)
	}
}

func TestNodeContextTellsAMemberToHandItsBranchToTheLead(t *testing.T) {
	g := Graph{Nodes: []Node{{Name: "app", Charter: Charter{Purpose: "Sells things."}}}}
	got := NodeContextForMember(g, "app", "lead-1")
	if !strings.Contains(got, "Steps: Hand your branch to your lead, lead-1, who merges.") {
		t.Fatalf("member context: %q", got)
	}
}
