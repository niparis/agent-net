package gateway

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestNodeSettingsOverridesAreStoredOnTheNode(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	projectNode(t, s, "shop")
	// An older gateway's maturity row selects nothing now.
	if err := s.seedLegacyMaturity("shop", "critical - money"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetNodeSetting("shop", protocol.SettingTestsBeforeMerge, protocol.TestsSuiteNewTests, "owner"); err != nil {
		t.Fatal(err)
	}
	res, err := s.NodeSettings("shop")
	if err != nil {
		t.Fatal(err)
	}
	if res.Overrides[protocol.SettingTestsBeforeMerge] != protocol.TestsSuiteNewTests {
		t.Fatalf("overrides: %#v", res.Overrides)
	}
	if res.Defaults.TestsBeforeMerge != protocol.TestsSuite || res.Effective.TestsBeforeMerge != protocol.TestsSuiteNewTests || res.Effective.WorkerSandbox != protocol.WorkersSandboxed {
		t.Fatalf("defaults/effective: %#v / %#v", res.Defaults, res.Effective)
	}
	g, err := s.Graph()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range g.Nodes {
		if n.Name == "shop" {
			found = true
			if n.Settings[protocol.SettingTestsBeforeMerge] != protocol.TestsSuiteNewTests {
				t.Fatalf("graph settings: %#v", n.Settings)
			}
		}
	}
	if !found {
		t.Fatal("node missing")
	}
	// An empty value clears the override.
	if err := s.SetNodeSetting("shop", protocol.SettingTestsBeforeMerge, "", "owner"); err != nil {
		t.Fatal(err)
	}
	if res, _ := s.NodeSettings("shop"); len(res.Overrides) != 0 {
		t.Fatalf("override was not cleared: %#v", res.Overrides)
	}
	if err := s.SetNodeSetting("shop", "nonsense", "x", "owner"); err == nil {
		t.Fatal("unknown setting accepted")
	}
	if err := s.SetNodeSetting("shop", protocol.SettingTestsBeforeMerge, "sometimes", "owner"); err == nil {
		t.Fatal("invalid value accepted")
	}
	if err := s.SetNodeSetting("ghost", protocol.SettingTestsBeforeMerge, protocol.TestsSuiteNewTests, "owner"); err == nil {
		t.Fatal("unknown node accepted")
	}
}

func TestNodeSettingsRemoval(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	projectNode(t, s, "shop")
	if err := s.SetNodeSetting("shop", protocol.SettingTestsBeforeMerge, protocol.TestsSuiteNewTests, "owner"); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveNode("shop", "owner"); err != nil {
		t.Fatal(err) // removal clears the setting with the node
	}
}

func TestWorkerPermissionsUseTheNetworkDefaultUntilAProjectOverride(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	projectNode(t, s, "shop")
	got, err := s.WorkerPermissions("n_test", "shop")
	if err != nil || got != protocol.WorkersSandboxed {
		t.Fatalf("network default: %q %v", got, err)
	}
	if err := s.SetNodeSetting("shop", protocol.SettingWorkerSandbox, protocol.WorkersSandboxed, "owner"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.WorkerPermissions("n_test", "shop"); got != protocol.WorkersSandboxed {
		t.Fatalf("node override: %q", got)
	}
	// The owner's project setting still wins over both.
	nodeID, _, err := s.CreateNode("worker-host", "linux")
	if err != nil {
		t.Fatal(err)
	}
	sid, err := s.UpsertSession(nodeID, protocol.SessionInfo{Harness: "claude", NativeID: "n1", Cwd: "/w/shop",
		Repo: protocol.RepoInfo{Project: "shop"}})
	if err != nil {
		t.Fatal(err)
	}
	_ = sid
	if err := s.SetNodeSetting("shop", protocol.SettingWorkerSandbox, protocol.WorkersSandboxed, "owner"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.WorkerPermissions(nodeID, "shop"); got != protocol.WorkersSandboxed {
		t.Fatalf("project setting: %q", got)
	}
	// A project with no node keeps today's default.
	if got, _ := s.WorkerPermissions("n_test", "other"); got != protocol.WorkersSandboxed {
		t.Fatalf("no node: %q", got)
	}
}

func TestNodeSettingsValuesAreClean(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ setting, value string }{
		{protocol.SettingMergeAuthority, protocol.MergeAsk},
		{protocol.SettingWorkerSandbox, protocol.WorkersSandboxed},
		{protocol.SettingTestsBeforeMerge, protocol.TestsSuite},
		{protocol.SettingDeployRule, protocol.DeployOwner},
	} {
		if err := protocol.ValidateNodeSetting(tc.setting, tc.value); err != nil {
			t.Errorf("%s=%s: %v", tc.setting, tc.value, err)
		}
	}
	if !strings.Contains(strings.Join(protocol.NodeSettingNames(), ","), protocol.SettingMergeAuthority) {
		t.Fatalf("setting names: %v", protocol.NodeSettingNames())
	}
}

func TestAgentNodeLoopSettings(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	if _, err := s.db.Exec(`INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES('homelab-lead','homelab-lead','',0,0,0)`); err != nil {
		t.Fatal(err)
	}
	// The CTO sets loop settings without a proposal (advice).
	if err := s.SetNodeSetting("homelab-lead", protocol.SettingLoopEvery, "30m", "cto"); err != nil {
		t.Fatalf("SetNodeSetting loop_every by cto: %v", err)
	}
	if err := s.SetNodeSetting("homelab-lead", protocol.SettingLoopPrompt, "PN50 migration loop", "cto"); err != nil {
		t.Fatalf("SetNodeSetting loop_prompt by cto: %v", err)
	}
	if err := s.SetNodeSetting("homelab-lead", protocol.SettingLoopMode, protocol.LoopModeOnChange, "cto"); err != nil {
		t.Fatalf("SetNodeSetting loop_mode by cto: %v", err)
	}
	if err := s.SetNodeSetting("homelab-lead", protocol.SettingLoopPlan, "PLAN.md", "cto"); err != nil {
		t.Fatalf("SetNodeSetting loop_plan by cto: %v", err)
	}
	res, err := s.NodeSettings("homelab-lead")
	if err != nil {
		t.Fatalf("NodeSettings: %v", err)
	}
	if res.Overrides[protocol.SettingLoopEvery] != "30m" {
		t.Errorf("loop_every = %q, want 30m", res.Overrides[protocol.SettingLoopEvery])
	}
	if res.Overrides[protocol.SettingLoopPrompt] != "PN50 migration loop" {
		t.Errorf("loop_prompt = %q, want PN50 migration loop", res.Overrides[protocol.SettingLoopPrompt])
	}
	if res.Overrides[protocol.SettingLoopMode] != protocol.LoopModeOnChange {
		t.Errorf("loop_mode = %q, want on_change", res.Overrides[protocol.SettingLoopMode])
	}
	if res.Overrides[protocol.SettingLoopPlan] != "PLAN.md" {
		t.Errorf("loop_plan = %q, want PLAN.md", res.Overrides[protocol.SettingLoopPlan])
	}

	// Clearing loop_every removes the override.
	if err := s.SetNodeSetting("homelab-lead", protocol.SettingLoopEvery, "", "cto"); err != nil {
		t.Fatalf("clear loop_every: %v", err)
	}
	res, err = s.NodeSettings("homelab-lead")
	if err != nil {
		t.Fatalf("NodeSettings after clear: %v", err)
	}
	if _, ok := res.Overrides[protocol.SettingLoopEvery]; ok {
		t.Errorf("loop_every still present after clear: %#v", res.Overrides)
	}
}
