package protocol

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/settings"
)

func TestNodeRulesAreTheNetworkDefaultsWithValidOverrides(t *testing.T) {
	want := NodeRules{TestsBeforeMerge: TestsSuite, MergeAuthority: MergeFull, WorkerSandbox: WorkersSandboxed, DeployRule: DeployBrief}
	if got := DefaultNodeRules(); got != want {
		t.Fatalf("defaults = %+v, want %+v", got, want)
	}
	got := NodeRulesFor(map[string]string{SettingMergeAuthority: MergeAsk, SettingDeployRule: DeployOwner, SettingTestsBeforeMerge: "sometimes"})
	want.MergeAuthority, want.DeployRule = MergeAsk, DeployOwner
	if got != want {
		t.Fatalf("overrides = %+v, want %+v", got, want)
	}
}

func TestValidateNodeSetting(t *testing.T) {
	if err := ValidateNodeSetting(SettingTestsBeforeMerge, TestsSuite); err != nil {
		t.Fatalf("valid setting refused: %v", err)
	}
	if err := ValidateNodeSetting(SettingMergeAuthority, "sometimes"); err == nil {
		t.Fatal("an invalid value was accepted")
	}
	if err := ValidateNodeSetting("nonsense", "x"); err == nil {
		t.Fatal("an unknown setting was accepted")
	}
}

// A worker's brief carries the owner's charter text only. The worker hands
// back; it does not merge, so the node's merge rule is not repeated there.
func TestCharterBriefIsTheOwnersTextOnly(t *testing.T) {
	n := Node{Name: "app", Kind: "component", Charter: Charter{Purpose: "Sells things."},
		Settings: map[string]string{SettingMergeAuthority: MergeAsk, SettingDeployRule: DeployOwner}}
	if got, want := CharterBrief(n), "Charter of app\npurpose: Sells things."; got != want {
		t.Fatalf("brief = %q, want %q", got, want)
	}
	bare := Node{Name: "bare", Settings: map[string]string{SettingMergeAuthority: MergeAsk}}
	if got := CharterBrief(bare); got != "" {
		t.Fatalf("a node with settings and no charter got a brief: %q", got)
	}
}

// The per-turn text names a rule only when it needs an approval, and never a
// maturity level. The default rules add no line.
func TestNodeContextNamesOnlyRulesThatNeedApproval(t *testing.T) {
	plain := Node{Name: "plain", Charter: Charter{Purpose: "Sells things."}}
	gated := Node{Name: "gated", Charter: Charter{Purpose: "Takes money."},
		Settings: map[string]string{SettingMergeAuthority: MergeAsk, SettingDeployRule: DeployOwner}}
	g := Graph{Nodes: []Node{plain, gated}}
	if got := NodeContext(g, "plain"); strings.Contains(got, "Steps:") || strings.Contains(got, "maturity") {
		t.Errorf("default rules added text: %q", got)
	}
	got := NodeContext(g, "gated")
	for _, want := range []string{"Steps: Merge always needs the owner's written approval", "Ask the owner before deploying"} {
		if !strings.Contains(got, want) {
			t.Errorf("gated context lacks %q: %q", want, got)
		}
	}
	if strings.Contains(got, "maturity") {
		t.Errorf("gated context names a maturity: %q", got)
	}
}

func TestNodeContextTellsAMemberToHandItsBranchToTheLead(t *testing.T) {
	g := Graph{Nodes: []Node{{Name: "app", Charter: Charter{Purpose: "Sells things."}}}}
	got := NodeContextForMember(g, "app", settings.Snapshot{}, "lead-1")
	if !strings.Contains(got, "Steps: Hand your branch to your lead, lead-1, who merges.") {
		t.Fatalf("member context: %q", got)
	}
}

// A deployer applies the target's deploy rule, not its own (decision 0022).
func TestNodeContextStatesTheDeployTargetsRule(t *testing.T) {
	g := Graph{
		Nodes: []Node{
			{Name: "homelab", Kind: "component", Charter: Charter{Purpose: "Runs the servers."}},
			{Name: "shop", Kind: "component", Settings: map[string]string{SettingDeployRule: DeployOwner}},
			{Name: "blog", Kind: "component"},
		},
		Edges: []Edge{{From: "homelab", To: "shop", Kind: "deploys"}, {From: "homelab", To: "blog", Kind: "deploys"}},
	}
	got := NodeContext(g, "homelab")
	for _, want := range []string{"You deploy shop: ask the owner before deploying", "You deploy blog: deploy as the brief says."} {
		if !strings.Contains(got, want) {
			t.Errorf("context lacks %q:\n%s", want, got)
		}
	}
}

func TestWorkerDeployApprovalUsesTargetRule(t *testing.T) {
	g := Graph{Nodes: []Node{{Name: "deployer"}, {Name: "shop", Settings: map[string]string{SettingDeployRule: DeployOwner}}, {Name: "blog"}},
		Edges: []Edge{{From: "deployer", To: "shop", Kind: "deploys"}, {From: "deployer", To: "blog", Kind: "deploys"}}}
	text := WorkerDeployApprovalRulesWithSettings(g, "deployer", settings.Snapshot{})
	if !strings.Contains(text, "shop") || !strings.Contains(text, "agent_message_send") || strings.Contains(text, "blog") {
		t.Fatalf("worker deploy rules: %q", text)
	}
}
