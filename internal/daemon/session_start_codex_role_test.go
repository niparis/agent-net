package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func codexRoleFixture(t *testing.T, configure ...func(*Config)) (*workerNode, *testGateway, *fakeShared) {
	t.Helper()
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	bins := fakeBin(t, "codex")
	n := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.HarnessPaths = bins
		c.CodexHome = f.home
		c.CodexInterval = 20 * time.Millisecond
		for _, apply := range configure {
			apply(c)
		}
	})
	return n, g, f
}

func sharedThreadParams(f *fakeShared, id string) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.threads[id].Params
}

func requireCodexRolePolicy(t *testing.T, params map[string]any) map[string]any {
	t.Helper()
	if params["approvalPolicy"] != "never" || params["sandbox"] != "danger-full-access" {
		t.Fatalf("role thread policy = %v", params)
	}
	cfg, _ := params["config"].(map[string]any)
	return cfg
}

// A merger needs unattended turns on the shared app server. The model effort
// must survive the permission policy.
func TestCodexRoleStartUsesUnattendedPolicy(t *testing.T) {
	n, _, f := codexRoleFixture(t)
	repo := newRepo(t, "shop")
	merger, err := n.d.mergerFolder(context.Background(), repo, "shop")
	if err != nil {
		t.Fatal(err)
	}
	r, err := n.d.prepareOwnerCodex(context.Background(), protocol.StartedSession{ID: "start_merger", Type: "merger", Harness: "codex", Path: merger, Model: "gpt-fake:high"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := requireCodexRolePolicy(t, sharedThreadParams(f, r.NativeID))
	if cfg["model_reasoning_effort"] != "high" {
		t.Fatalf("model effort lost: %v", cfg)
	}
}

// The policy also applies when a saved merger is woken by a message.
func TestCodexRoleWakeKeepsUnattendedPolicy(t *testing.T) {
	n, g, f := codexRoleFixture(t)
	dir := t.TempDir()
	id, err := g.gw.Store().UpsertSession(n.d.NodeID(), protocol.SessionInfo{Harness: "codex", NativeID: "sleeping-merger", Cwd: dir})
	if err != nil {
		t.Fatal(err)
	}
	a := protocol.AgentView{SessionID: id, Type: "merger", Harness: "codex", NativeID: "sleeping-merger", Cwd: dir}
	if err := n.d.wakeCodex(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	cfg := requireCodexRolePolicy(t, sharedThreadParams(f, a.NativeID))
	if shell, ok := cfg["shell_environment_policy"].(map[string]any); !ok || len(shell) != 1 || shell["set"] == nil {
		t.Fatalf("woken merger session lacks its launch marker: %v", shell)
	}
}

func TestCodexRoleManualResumeKeepsUnattendedPolicy(t *testing.T) {
	n, g, f := codexRoleFixture(t)
	dir := t.TempDir()
	id, err := g.gw.Store().UpsertSession(n.d.NodeID(), protocol.SessionInfo{Harness: "codex", NativeID: "saved-merger", Cwd: dir})
	if err != nil {
		t.Fatal(err)
	}
	a := protocol.AgentView{SessionID: id, Type: "merger", NodeID: n.d.NodeID(), Harness: "codex", NativeID: "saved-merger", Cwd: dir}
	if _, err := n.d.resumeAgent(context.Background(), a, "", "", false, nil); err != nil {
		t.Fatal(err)
	}
	requireCodexRolePolicy(t, sharedThreadParams(f, a.NativeID))
}

// Developer instructions outrank later user turns and cannot change while a
// thread lives, so they must hold no charter: a charter edit reaches the thread
// through its next turn instead.
func TestCodexStartAndResumeInstructionsCarryNoCharter(t *testing.T) {
	n, g, f := codexRoleFixture(t)
	repo := newRepo(t, "shop")
	cliClient(t, n.node).mustCall("node_add", map[string]string{"name": "shop"})
	if err := g.gw.Store().SetCharter("shop", "purpose", "Sell shoes to the owner. Never ship on Fridays.", "owner"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	r, err := n.d.prepareOwnerCodex(ctx, protocol.StartedSession{ID: "start_shop", Harness: "codex", Path: repo, Project: "shop", Model: "gpt-fake:high", InitialPrompt: "You are the shop agent."})
	if err != nil {
		t.Fatal(err)
	}
	check := func(step string, params map[string]any) {
		dev, _ := params["developerInstructions"].(string)
		if !strings.Contains(dev, "You are the shop agent.") {
			t.Errorf("%s: instructions lost the role: %q", step, dev)
		}
		for _, charter := range []string{"Sell shoes", "Never ship on Fridays", "Your charter"} {
			if strings.Contains(dev, charter) {
				t.Errorf("%s: instructions carry the charter (%q): %q", step, charter, dev)
			}
		}
	}
	check("start", sharedThreadParams(f, r.NativeID))
	resumed, err := n.d.prepareOwnerCodexThread(ctx, r, true)
	if err != nil {
		t.Fatal(err)
	}
	check("resume", sharedThreadParams(f, resumed.NativeID))
}

func TestCodexResumeAndWakeKeepModel(t *testing.T) {
	n, g, f := codexRoleFixture(t)
	dir := t.TempDir()
	id, err := g.gw.Store().UpsertSession(n.d.NodeID(), protocol.SessionInfo{
		Harness: "codex", NativeID: "model-thread", Cwd: dir, RequestedModel: "gpt-5.4:high",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.gw.Store().SetSessionOffline(n.d.NodeID(), id); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := n.d.sessionResume(ctx, protocol.SessionResumeRequest{SessionID: id}); err != nil {
		t.Fatal(err)
	}
	params := sharedThreadParams(f, "model-thread")
	cfg, _ := params["config"].(map[string]any)
	if params["model"] != "gpt-5.4" || cfg["model_reasoning_effort"] != "high" {
		t.Fatalf("resume thread params = %v, want model=gpt-5.4 effort=high", params)
	}
	eventually(t, "resumed codex session shows model", func() bool {
		a := n.agentOf(t, id)
		return a != nil && a.Model == "gpt-5.4" && a.RequestedModel == "gpt-5.4:high"
	})

	if _, err := n.d.sessionStopLocal(ctx, id); err != nil {
		t.Fatal(err)
	}
	eventually(t, "stopped thread offline", func() bool {
		a := n.agentOf(t, id)
		return a != nil && !a.Online
	})
	a, err := n.d.agentView(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.d.wakeCodex(ctx, a); err != nil {
		t.Fatal(err)
	}
	params = sharedThreadParams(f, "model-thread")
	cfg, _ = params["config"].(map[string]any)
	if params["model"] != "gpt-5.4" || cfg["model_reasoning_effort"] != "high" {
		t.Fatalf("wake thread params = %v, want model=gpt-5.4 effort=high", params)
	}

	if _, err := n.d.sessionStopLocal(ctx, id); err != nil {
		t.Fatal(err)
	}
	eventually(t, "stopped thread offline before explicit resume", func() bool {
		a := n.agentOf(t, id)
		return a != nil && !a.Online
	})
	if _, err := n.d.sessionResume(ctx, protocol.SessionResumeRequest{SessionID: id, Model: "gpt-5.5:low"}); err != nil {
		t.Fatal(err)
	}
	params = sharedThreadParams(f, "model-thread")
	cfg, _ = params["config"].(map[string]any)
	if params["model"] != "gpt-5.5" || cfg["model_reasoning_effort"] != "low" {
		t.Fatalf("explicit resume thread params = %v, want model=gpt-5.5 effort=low", params)
	}
	eventually(t, "explicit resumed codex session shows model", func() bool {
		a := n.agentOf(t, id)
		return a != nil && a.RequestedModel == "gpt-5.5:low"
	})
}
