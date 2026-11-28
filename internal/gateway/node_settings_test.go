package gateway

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestNodeSettingsOverridesAreStoredOnTheNode(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	if err := s.AddArchitect("shop", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := s.seedLegacyCharter("shop", "maturity", "critical - money", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetNodeSetting("shop", protocol.SettingMergeAuthority, protocol.MergeAsk, "owner"); err != nil {
		t.Fatal(err)
	}
	res, err := s.NodeSettings("shop")
	if err != nil {
		t.Fatal(err)
	}
	if res.Overrides[protocol.SettingMergeAuthority] != protocol.MergeAsk {
		t.Fatalf("overrides: %#v", res.Overrides)
	}
	if res.Defaults.MergeAuthority != protocol.MergeAsk || res.Effective.WorkerSandbox != protocol.WorkersSandboxed {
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
			if n.Settings[protocol.SettingMergeAuthority] != protocol.MergeAsk {
				t.Fatalf("graph settings: %#v", n.Settings)
			}
		}
	}
	if !found {
		t.Fatal("node missing")
	}
	// An empty value clears the override.
	if err := s.SetNodeSetting("shop", protocol.SettingMergeAuthority, "", "owner"); err != nil {
		t.Fatal(err)
	}
	if res, _ := s.NodeSettings("shop"); len(res.Overrides) != 0 {
		t.Fatalf("override was not cleared: %#v", res.Overrides)
	}
	if err := s.SetNodeSetting("shop", "nonsense", "x", "owner"); err == nil {
		t.Fatal("unknown setting accepted")
	}
	if err := s.SetNodeSetting("shop", protocol.SettingMergeAuthority, "sometimes", "owner"); err == nil {
		t.Fatal("invalid value accepted")
	}
	if err := s.SetNodeSetting("ghost", protocol.SettingMergeAuthority, protocol.MergeAsk, "owner"); err == nil {
		t.Fatal("unknown node accepted")
	}
}

func TestNodeSettingsUndoAndNodeRemoval(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	if err := s.AddArchitect("shop", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetNodeSetting("shop", protocol.SettingDeployRule, protocol.DeployOwner, "owner"); err != nil {
		t.Fatal(err)
	}
	rows, err := s.db.Query(`SELECT revision FROM setting_history WHERE key='delivery.pipeline.deploy.approver' AND scope='shop' ORDER BY revision DESC LIMIT 1`)
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	if rows.Next() {
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
	}
	rows.Close()
	if id == 0 {
		t.Fatal("no setting history")
	}
	if _, err := s.UndoSettings(id, "owner"); err != nil {
		t.Fatal(err)
	}
	if res, _ := s.NodeSettings("shop"); len(res.Overrides) != 0 {
		t.Fatalf("undo left an override: %#v", res.Overrides)
	}
	// A node with a setting can still be removed: removal records and clears
	// the setting with the node.
	if err := s.SetNodeSetting("shop", protocol.SettingDeployRule, protocol.DeployOwner, "owner"); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveArchitect("shop", "owner"); err != nil {
		t.Fatal(err) // removal clears the setting with the node
	}
}

func TestWorkerPermissionsUseTheNodesMaturityUntilAProjectOverride(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	if err := s.AddArchitect("shop", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := s.seedLegacyCharter("shop", "maturity", "critical", "owner"); err != nil {
		t.Fatal(err)
	}
	got, err := s.WorkerPermissions("n_test", "shop")
	if err != nil || got != protocol.WorkersSandboxed {
		t.Fatalf("critical maturity: %q %v", got, err)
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
	// A node with no maturity keeps today's default.
	if got, _ := s.WorkerPermissions("n_test", "other"); got != protocol.WorkersSandboxed {
		t.Fatalf("no maturity: %q", got)
	}
}

func TestNodeSettingsValuesAreClean(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ setting, value string }{
		{protocol.SettingMergeAuthority, protocol.MergeAsk},
		{protocol.SettingWorkerSandbox, protocol.WorkersSandboxed},
		{protocol.SettingTestsBeforeMerge, protocol.TestsSuite},
		{protocol.SettingJudgeConsumers, protocol.JudgeStrict},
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

func TestAgentNodeCharterAndEdgeRejected(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	if _, err := s.db.Exec(`INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES('homelab-lead','homelab-lead','',0,0,0)`); err != nil {
		t.Fatal(err)
	}
	if err := s.AddArchitect("shop", "owner"); err != nil {
		t.Fatal(err)
	}

	// charter_set on an agent node must be rejected and write no charter_values row at any level for that id.
	if err := s.SetCharter("homelab-lead", "purpose", "stand alone", "owner"); err == nil {
		t.Fatal("SetCharter on agent node was accepted; want rejection")
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM charter_values WHERE scope='homelab-lead'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("charter_values has %d rows for homelab-lead, want 0", count)
	}
	g, err := s.Graph()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range g.Nodes {
		if n.Name == "homelab-lead" {
			t.Fatalf("Graph() contains homelab-lead as a node: %+v", n)
		}
	}

	// An edge with an agent id endpoint must be rejected.
	if err := s.SetEdge(protocol.Edge{From: "homelab-lead", To: "shop", Kind: "depends"}, "owner"); err == nil {
		t.Fatal("SetEdge with agent node as source was accepted; want rejection")
	}
	if err := s.SetEdge(protocol.Edge{From: "shop", To: "homelab-lead", Kind: "depends"}, "owner"); err == nil {
		t.Fatal("SetEdge with agent node as target was accepted; want rejection")
	}
}
