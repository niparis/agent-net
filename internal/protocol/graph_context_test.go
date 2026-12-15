package protocol

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/settings"
)

func contextGraph() Graph {
	return Graph{
		Nodes: []Node{
			{Name: "cogforge", Kind: "component", Charter: Charter{
				Purpose:  "Generic document and evidence API.",
				Maturity: "mature - careful with breaking changes.",
				Accepts:  "Generic endpoints and bug fixes from any consumer.",
				Refuses:  "Client-specific endpoints for one consumer.",
				Escalate: "Breaking API changes: ask the owner.",
				Rules:    "Deploys go through homelab.",
			}},
			{Name: "tenebrae", Kind: "component", Charter: Charter{Maturity: "early - speed over safety."}},
			{Name: "wbg-architect", Kind: "architect", Charter: Charter{Purpose: "Look after WBG."}},
			{Name: "homelab", Kind: "component", Charter: Charter{Maturity: "growing - deploys matter."}},
		},
		Edges: []Edge{
			{From: "tenebrae", To: "cogforge", Kind: "depends", Rule: "normal"},
			{From: "cogforge", To: "homelab", Kind: "depends", Rule: "normal"},
		},
	}
}

func TestNodeContextIsShortAndSaysTheEdgesThatMatter(t *testing.T) {
	got := NodeContext(contextGraph(), "cogforge")
	for _, want := range []string{
		"[agent-net]",
		"cogforge",
		"mature - careful with breaking changes.",
		"Generic endpoints and bug fixes from any consumer.",
		"Client-specific endpoints for one consumer.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("context lacks %q:\n%s", want, got)
		}
	}
	if !strings.Contains(got, "rules: Deploys go through homelab.") {
		t.Fatalf("missing house rules: %s", got)
	}
	// The neighbours are names only: their own charters are read with
	// agent_graph_read when needed (decision 0205).
	if strings.Contains(got, "early - speed over safety") || strings.Contains(got, "Decide, do not defer") {
		t.Errorf("context carries text it no longer sends:\n%s", got)
	}
	// What only agent_graph_read needs stays out of every turn.
	for _, gone := range []string{"Neighbours", "feature_requests", "escalate", "Breaking API changes"} {
		if strings.Contains(got, gone) {
			t.Errorf("per-turn context still carries %q:\n%s", gone, got)
		}
	}
	if n := strings.Count(got, "\n"); n > 4 {
		t.Errorf("context has %d lines, want at most 5:\n%s", n+1, got)
	}
	if strings.Contains(got, "\u2014") {
		t.Errorf("em dash:\n%s", got)
	}
}

// A fixture shaped like a live session: global, repo and agent rules joined in
// one effective charter. The size is logged so the saving shows in the run.
func TestNodeContextSizeWithGlobalRepoAndAgentRules(t *testing.T) {
	g := contextGraph()
	g.Nodes[0].Charter.Rules = "Global: keep replies short; never touch secrets. Repo: deploys go through homelab. Agent: write the test first."
	g.Nodes[0].Charter.FeatureRequests = "Propose generic additions with a reason; send client ideas to the client project."
	g.Nodes[0].Charter.Escalate = "Breaking API changes: bring options to the owner; spending money; deleting data."
	got := NodeContext(g, "cogforge")
	t.Logf("per-turn context: %d chars", len(got))
	if len(got) > 900 {
		t.Errorf("per-turn context is %d chars:\n%s", len(got), got)
	}
}

func TestNodeContextIsEmptyWithoutACharter(t *testing.T) {
	g := contextGraph()
	g.Nodes = append(g.Nodes, Node{Name: "bare", Kind: "component"})
	if got := NodeContext(g, "bare"); got != "" {
		t.Errorf("a node without a charter got context:\n%s", got)
	}
	if got := NodeContext(g, "unknown"); got != "" {
		t.Errorf("an unknown node got context:\n%s", got)
	}
}

func TestDeliveryAssignmentsAppearInNodeContext(t *testing.T) {
	g := Graph{Nodes: []Node{{Name: "demo", Kind: "component"}, {Name: "merger", Kind: "architect"}},
		Edges: []Edge{{From: "merger", To: "demo", Kind: "reviews"}, {From: "merger", To: "demo", Kind: "merges"}}}
	for name, wants := range map[string][]string{
		"merger": {"You own review and merge for demo."},
		"demo":   {"merger owns review and merge for your project."},
	} {
		text := NodeContext(g, name)
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("%s context lacks %q: %s", name, want, text)
			}
		}
	}
}

func TestDeliveryAssignmentContextNamesPhase(t *testing.T) {
	g := Graph{Nodes: []Node{{Name: "demo"}, {Name: "runner"}}, Edges: []Edge{{From: "runner", To: "demo", Kind: "tests_after_merge"}}}
	if text := NodeContext(g, "runner"); !strings.Contains(text, "test after merge") {
		t.Fatalf("missing phase in assignment: %q", text)
	}
}

func TestDeliveryAssignedDeployerGetsTargetApprovalRule(t *testing.T) {
	g := Graph{Nodes: []Node{{Name: "deployer", Kind: "architect"}, {Name: "app", Kind: "component", Charter: Charter{Maturity: "critical"}}},
		Edges: []Edge{{From: "deployer", To: "app", Kind: "delivery_deploys"}}}
	for _, text := range []string{NodeContext(g, "deployer"), WorkerDeployApprovalRulesWithSettings(g, "deployer", settings.Snapshot{})} {
		if !strings.Contains(text, "app") || !strings.Contains(text, "agent_message_send") {
			t.Fatalf("assigned deployer does not get target's approval rule: %q", text)
		}
	}
}

func TestCharterBriefHasTheWholeCharter(t *testing.T) {
	node := contextGraph().Nodes[0]
	got := CharterBrief(node)
	for _, want := range []string{
		"Charter of cogforge",
		"purpose: Generic document and evidence API.",
		"maturity: mature - careful with breaking changes.",
		"accepts: Generic endpoints and bug fixes from any consumer.",
		"refuses: Client-specific endpoints for one consumer.",
		"escalate: Breaking API changes: ask the owner.",
		"rules: Deploys go through homelab.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("brief lacks %q:\n%s", want, got)
		}
	}
	if got := CharterBrief(Node{Name: "bare", Kind: "component"}); got != "" {
		t.Errorf("a node without a charter got a brief:\n%s", got)
	}
}

func TestRelationText(t *testing.T) {
	g := contextGraph()
	tests := []struct {
		name, from, to, want string
	}{
		{"consumer", "tenebrae", "cogforge", "tenebrae is a consumer of your node cogforge"},
		{"none", "name-that-is-not-here", "cogforge", "no graph relation"},
	}
	for _, tc := range tests {
		got := RelationText(g, tc.from, tc.to)
		if !strings.Contains(got, tc.want) || !strings.HasPrefix(got, "[agent-net]") {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	for _, same := range [][2]string{{"cogforge", "cogforge"}, {"", "cogforge"}, {"cogforge", ""}} {
		if got := RelationText(g, same[0], same[1]); got != "" {
			t.Errorf("%q -> %q got %q", same[0], same[1], got)
		}
	}
}

// Delivery steps are grouped by who holds them: one sentence per owner of a
// project and one per target of a node, in edge order, and the approvals come
// after the grouped sentences.
func TestDeliveryStepsGroupByOwnerAndTargetInEdgeOrder(t *testing.T) {
	g := Graph{
		Nodes: []Node{{Name: "app", Kind: "component"}, {Name: "other", Kind: "component"}, {Name: "merger", Kind: "architect"}, {Name: "runner", Kind: "component"}},
		Edges: []Edge{
			{From: "merger", To: "app", Kind: "reviews"},
			{From: "merger", To: "other", Kind: "tests"},
			{From: "merger", To: "app", Kind: "merges"},
			{From: "merger", To: "app", Kind: "approves"},
			{From: "runner", To: "app", Kind: "tests_after_merge"},
		},
	}
	label := func(kind string) string { return DeliveryEdgeRef(kind).String() }
	approve := label("approves")
	assertInOrder(t, NodeContext(g, "merger"),
		"You own "+joinAnd([]string{label("reviews"), label("merges")})+" for app.",
		"You own "+label("tests")+" for other.",
		"You are assigned "+approve+" for app, subject to its approval rule.")
	assertInOrder(t, NodeContext(g, "app"),
		"merger owns "+joinAnd([]string{label("reviews"), label("merges")})+" for your project.",
		"runner owns "+label("tests_after_merge")+" for your project.",
		"merger is assigned "+approve+" for your project, subject to the approval rule.")
}

func assertInOrder(t *testing.T, text string, wants ...string) {
	t.Helper()
	at := 0
	for _, want := range wants {
		i := strings.Index(text[at:], want)
		if i < 0 {
			t.Fatalf("want %q after the earlier lines, in:\n%s", want, text)
		}
		at += i + len(want)
	}
}
