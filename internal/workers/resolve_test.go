package workers

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func testResolveDeps() CoordDeps {
	return withCallerRule(CoordDeps{
		ModelUsage: func(nodeID, harness string, window time.Duration) (map[string]int, error) {
			return nil, nil
		},
		FailedModels: func(nodeID, harness string) (map[string]time.Time, error) {
			return nil, nil
		},
		SucceededModels: func(nodeID, harness string) (map[string]time.Time, error) {
			return nil, nil
		},
		ModelAuthBlocked: func(nodeID, harness, model string) (bool, error) {
			return false, nil
		},
	})
}

func researchNode() *protocol.NodeView {
	return &protocol.NodeView{
		NodeID:   "n_research",
		Hostname: "research",
		Online:   true,
		Launch:   boolPtr(true),
		Harnesses: []protocol.HarnessInfo{
			{Name: "codex", SignedIn: "yes", Models: []string{"gpt-5.3-codex", "gpt-5.4"}},
			{Name: "opencode", SignedIn: "yes", Models: []string{"opencode-go/deepseek-v4.1-flash"}},
			{Name: "claude", SignedIn: "yes"},
			{Name: "cursor", SignedIn: "yes", Models: []string{"muse-ember-1.1-xhigh", "composer-2.5"}},
		},
	}
}

func TestWorkerHarnessOrderResolvesCursorOnlyModel(t *testing.T) {
	t.Parallel()
	s, c := openTestCoordinator(t, testResolveDeps())
	if err := s.AddWorkerProfile(protocol.WorkerProfile{
		Name:    "muse ember 1.1 xhigh cursor",
		Harness: "cursor",
		Model:   "muse-ember-1.1-xhigh",
		Effort:  "xhigh",
	}, "owner"); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name           string
		cursorSignedIn string
	}{
		{"cursor signed in", "yes"},
		{"cursor sign-in unknown", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := researchNode()
			node.Harnesses[3].SignedIn = tc.cursorSignedIn
			order, _, err := c.WorkerHarnessOrder(node, "muse-ember-1.1-xhigh", nil)
			if err != nil {
				t.Fatalf("WorkerHarnessOrder returned error: %v", err)
			}
			if len(order) != 1 || order[0].Harness != "cursor" || order[0].Model != "muse-ember-1.1-xhigh" {
				t.Fatalf("got order %+v, want only cursor muse-ember-1.1-xhigh", order)
			}
		})
	}
}

func TestWorkerHarnessOrderRefusesUnlistedModel(t *testing.T) {
	t.Parallel()
	_, c := openTestCoordinator(t, testResolveDeps())
	node := researchNode()

	order, _, err := c.WorkerHarnessOrder(node, "no-such-model-999", nil)
	if err == nil {
		t.Fatalf("expected refusal for unlisted model, got order %+v", order)
	}
	msg := err.Error()
	for _, want := range []string{"research", "no-such-model-999", "claude", "codex", "cursor", "opencode"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal %q missing %q", msg, want)
		}
	}
}

func TestWorkerHarnessOrderPrefersListedMatchOverUnlisted(t *testing.T) {
	t.Parallel()
	_, c := openTestCoordinator(t, testResolveDeps())
	node := &protocol.NodeView{
		NodeID:   "n_research",
		Hostname: "research",
		Harnesses: []protocol.HarnessInfo{
			{Name: "codex", SignedIn: "yes"},
			{Name: "cursor", SignedIn: "yes", Models: []string{"muse-ember-1.1-xhigh"}},
		},
	}

	order, _, err := c.WorkerHarnessOrder(node, "muse-ember-1.1-xhigh", nil)
	if err != nil {
		t.Fatalf("WorkerHarnessOrder returned error: %v", err)
	}
	if len(order) != 1 || order[0].Harness != "cursor" {
		t.Fatalf("got order %+v, want only cursor", order)
	}
}

func TestWorkerHarnessOrderExplicitProfileStillWorks(t *testing.T) {
	t.Parallel()
	s, c := openTestCoordinator(t, testResolveDeps())
	if err := s.AddWorkerProfile(protocol.WorkerProfile{
		Name:    "muse ember 1.1 xhigh cursor",
		Harness: "cursor",
		Model:   "muse-ember-1.1-xhigh",
		Effort:  "xhigh",
	}, "owner"); err != nil {
		t.Fatal(err)
	}

	node := researchNode()
	order, _, err := c.WorkerHarnessOrder(node, "muse ember 1.1 xhigh cursor", nil)
	if err != nil {
		t.Fatalf("WorkerHarnessOrder returned error: %v", err)
	}
	if len(order) != 1 || order[0].Harness != "cursor" || order[0].Model != "muse-ember-1.1-xhigh:xhigh" {
		t.Fatalf("got order %+v, want cursor muse-ember-1.1-xhigh:xhigh", order)
	}
}

func TestWorkerStartResolvesModelToCursorWithoutHarness(t *testing.T) {
	t.Parallel()
	node := researchNode()
	deps := testResolveDeps()
	deps.Agent = func(sessionID string) (protocol.AgentView, bool, error) {
		return protocol.AgentView{SessionID: sessionID, NodeID: "n_research", Harness: "codex"}, true, nil
	}
	deps.Projects = func(name string) ([]protocol.ProjectView, error) {
		return []protocol.ProjectView{{NodeID: "n_research", Hostname: "research", Name: "uadd3", Path: "/tmp/uadd3"}}, nil
	}
	deps.NodesInfo = func() (protocol.NodesInfo, error) {
		return protocol.NodesInfo{Nodes: []protocol.NodeView{*node}}, nil
	}
	deps.WorkerPermissions = func(nodeID, project string) (string, error) {
		return "full", nil
	}
	deps.SkipBriefChecks = func() bool { return true }
	deps.OwnerQuotas = func(nodeID string) *protocol.Quotas { return nil }
	deps.NodeConn = func(nodeID string) NodeCall {
		return func(ctx context.Context, method string, payload any) (json.RawMessage, error) {
			t.Fatalf("unexpected node call %s during validate", method)
			return nil, nil
		}
	}
	s := openTestStore(t, func(d *StoreDeps) {
		d.Agents = func(protocol.QueryAgents) ([]protocol.AgentView, error) { return nil, nil }
	})
	deps.Now = s.now
	c := NewCoordinator(s, deps)
	t.Cleanup(c.Close)

	ans, err := c.Start(context.Background(), "n_research", protocol.WorkerStartFrame{
		Owner: "s_caller",
		WorkerStartRequest: protocol.WorkerStartRequest{
			Project: "uadd3",
			Task:    "test task",
			Model:   "muse-ember-1.1-xhigh",
		},
	}, true)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if ans.Harness != "cursor" || ans.Model != "muse-ember-1.1-xhigh" {
		t.Fatalf("got %s %s, want cursor muse-ember-1.1-xhigh", ans.Harness, ans.Model)
	}

	_, err = c.Start(context.Background(), "n_research", protocol.WorkerStartFrame{
		Owner: "s_caller",
		WorkerStartRequest: protocol.WorkerStartRequest{
			Project: "uadd3",
			Task:    "test task",
			Model:   "no-such-model-999",
		},
	}, true)
	if err == nil {
		t.Fatal("expected Start to refuse unlisted model")
	}
	for _, want := range []string{"research", "no-such-model-999", "claude", "codex", "cursor", "opencode"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Start refusal %q missing %q", err.Error(), want)
		}
	}
}

func TestWorkerHarnessOrderResolvesClaudeModelNames(t *testing.T) {
	t.Parallel()
	_, c := openTestCoordinator(t, testResolveDeps())
	node := researchNode()

	for _, model := range []string{"claude-sonnet-5-6", "opus", "sonnet", "haiku", "fable", "opus[1m]", "sonnet[1m]", "haiku[1m]", "fable[1m]", "opus:high"} {
		t.Run(model, func(t *testing.T) {
			order, _, err := c.WorkerHarnessOrder(node, model, nil)
			if err != nil {
				t.Fatalf("WorkerHarnessOrder(%q) returned error: %v", model, err)
			}
			if len(order) != 1 || order[0].Harness != "claude" || order[0].Model != model {
				t.Fatalf("WorkerHarnessOrder(%q) = %+v, want only claude %s", model, order, model)
			}
		})
	}
}

func TestResolveWorkerModelExplicitHarnessStillTriesMissingModel(t *testing.T) {
	t.Parallel()
	_, c := openTestCoordinator(t, testResolveDeps())
	node := researchNode()
	model, note, err := c.ResolveWorkerModel(node, &node.Harnesses[0], "codex", "luna 9", "", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if model != "luna 9" {
		t.Fatalf("got model %q, want luna 9", model)
	}
	if !strings.Contains(note, "not in the last model list") || !strings.Contains(note, "the start will test it") {
		t.Fatalf("unexpected note: %q", note)
	}
}
