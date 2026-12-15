package daemon

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/mcpserver"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

func TestCTOOpsHavePurposeSchemaExampleAndGate(t *testing.T) {
	gates := map[string]bool{"direct": true, "owner_words": true, "irreversible": true}
	seen := map[string]bool{}
	for _, op := range mcpserver.CTOOps() {
		if seen[op.Name] {
			t.Errorf("%s is listed twice", op.Name)
		}
		seen[op.Name] = true
		if strings.TrimSpace(op.Purpose) == "" {
			t.Errorf("%s has no purpose", op.Name)
		}
		if op.Example == "" {
			t.Errorf("%s has no example", op.Name)
		}
		if op.Schema == nil {
			t.Errorf("%s has no schema", op.Name)
		}
		gate := ctoOpGate(op)
		if !gates[gate] {
			t.Errorf("%s has gate %q", op.Name, gate)
			continue
		}
		if op.Method != "" {
			if _, ok := protocol.CTOOperatorMethods()[op.Method]; !ok {
				t.Errorf("%s names unlisted owner operation %s", op.Name, op.Method)
			}
			if gate != "direct" {
				t.Errorf("%s owner operation has gate %s", op.Name, gate)
			}
			continue
		}
		if op.Action == "" {
			// A typed tool, such as step_report, has one class of its own.
			if _, ok := ctoToolClasses[op.Tool]; !ok {
				t.Errorf("%s runs unclassified tool %s", op.Name, op.Tool)
			}
			continue
		}
		spec, ok := mcpserver.CTOActionFor(op.Tool, op.Action)
		if !ok {
			t.Errorf("%s action %s.%s has no class", op.Name, op.Tool, op.Action)
			continue
		}
		if spec.Class == mcpserver.CTOActionOwnerOnly && gate != "owner_words" {
			t.Errorf("%s owner-only op has gate %s", op.Name, gate)
		}
	}
	for name, want := range map[string]string{
		"gateway_backup": "direct",
		"step_report":    "direct",
	} {
		op, ok := mcpserver.CTOOpByName(name)
		if !ok {
			t.Fatalf("missing op %s", name)
		}
		if got := ctoOpGate(op); got != want {
			t.Errorf("%s gate = %s, want %s", name, got, want)
		}
	}
}

func TestCTOOpsListGroupsAndFilter(t *testing.T) {
	groups := ctoOpsCatalog("")
	if len(groups) != len(ctoOpsGroupNames()) {
		t.Fatalf("groups = %+v", groups)
	}
	seen := map[string]bool{}
	for _, group := range groups {
		if len(group.Ops) == 0 {
			t.Errorf("empty group %s", group.Name)
		}
		for _, op := range group.Ops {
			seen[op.Name] = true
		}
	}
	for _, name := range []string{"gateway_backup", "step_report", "permission_apply"} {
		if !seen[name] {
			t.Errorf("op list misses %s", name)
		}
	}
	filtered := ctoOpsCatalog("backup")
	if len(filtered) != 1 || len(filtered[0].Ops) != 1 || filtered[0].Ops[0].Name != "gateway_backup" {
		t.Fatalf("filter backup = %+v", filtered)
	}
}

func TestCTOOpResolvesToTheSamePathAsTheTypedTool(t *testing.T) {
	// step_report runs agent_step_report.
	op, tool, args, err := ctoOpCall(json.RawMessage(`{"method":"step_report","args":{"change":"ch_1","step":"review","result":"pass","commit":"0123456789012345678901234567890123456789"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if op.Name != "step_report" || tool != "agent_step_report" {
		t.Fatalf("step_report route %s %s", op.Name, tool)
	}
	var stepArgs map[string]any
	if err := json.Unmarshal(args, &stepArgs); err != nil {
		t.Fatal(err)
	}
	if stepArgs["change"] != "ch_1" {
		t.Fatalf("step args %s", args)
	}

	// Owner ops run settings_change area operator.
	op, tool, args, err = ctoOpCall(json.RawMessage(`{"method":"gateway_backup","args":{"path":"/tmp/bak"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if op.Name != "gateway_backup" || tool != "settings_change" {
		t.Fatalf("owner op route %s %s", op.Name, tool)
	}
	var ownerArgs map[string]any
	if err := json.Unmarshal(args, &ownerArgs); err != nil {
		t.Fatal(err)
	}
	if ownerArgs["area"] != "operator" || ownerArgs["method"] != "gateway_backup" {
		t.Fatalf("owner args %s", args)
	}
}

func TestCTOOpIncompleteIrreversibleRunsNothing(t *testing.T) {
	for _, raw := range []string{
		`{"method":"permission_apply","args":{"rules":["Bash(make:*)"],"targets":["demo"]}}`,
	} {
		if _, _, _, err := ctoOpCall(json.RawMessage(raw)); err == nil {
			t.Errorf("%s ran", raw)
			continue
		} else if !strings.Contains(err.Error(), "Schema:") || !strings.Contains(err.Error(), "Example:") {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

func TestCTOOpUnknownArgumentIsRefused(t *testing.T) {
	for _, raw := range []string{`{"method":"loop_resume","args":{"node":"demo","owner_words":"resume the loop","bogus":true}}`} {
		if _, _, _, err := ctoOpCall(json.RawMessage(raw)); err == nil || !strings.Contains(err.Error(), "bogus") {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

func TestCTOOpsListPinsNoAliases(t *testing.T) {
	aliases := []string{
		"apps_list", "app_grant", "app_ungrant", "app_rename", "app_revoke",
		"public_status", "public_on", "public_off", "machine_remove",
		"machine_rotate", "process_stop", "session_replace", "node_remove",
		"repo_archive", "agent_tombstone",
		"learned_list", "learned_view", "learned_answer",
		"permission_reject", "permission_undo",
		"inbox_list", "asks_list", "ask_history", "desk_log",
		"ask_undo", "ask_mark", "sign_in_list",
		"onboarding_get", "onboarding_set", "operator_undo",
	}
	for _, alias := range aliases {
		if _, ok := mcpserver.CTOOpByName(alias); ok {
			t.Errorf("cto_ops still includes moved or retired op %s", alias)
		}
	}
	ops := mcpserver.CTOOps()
	if len(ops) != 49 {
		t.Fatalf("expected 49 ops, got %d", len(ops))
	}
}

// Wave 5C-1 removes the owner operations that a first-class CTO tool already
// covers. The daemon handlers stay for the TUI and CLI; only the CTO op tier
// and its allowlist drop the duplicates.
func TestDuplicateOwnerOpsAreNotInTheCTOOpTier(t *testing.T) {
	duplicates := strings.Fields("nodes list projects workers graph_get graph_view settings_owner_read protected_providers_get node_settings_get edge_set sessions_archive session_stop session_resume")
	for _, name := range duplicates {
		if _, ok := mcpserver.CTOOpByName(name); ok {
			t.Errorf("cto_ops still lists duplicate op %s", name)
		}
		if _, ok := protocol.CTOOperatorMethods()[name]; ok {
			t.Errorf("the CTO allowlist still carries duplicate op %s", name)
		}
	}
	for _, name := range strings.Fields("agent_machines_find agent_sessions_find agent_projects_find agent_workers_find agent_graph_read agent_settings_read agent_protected_providers_get graph_change sessions_archive session_change") {
		if !toolcatalog.Allows(toolcatalog.RoleCTO, name) {
			t.Errorf("the CTO lost %s, which covers a removed op", name)
		}
	}
}

func TestRetiredGraphOperationsAreNotExposed(t *testing.T) {
	for _, name := range []string{"charter_history", "edge_history", "cto_graph_history", "graph_undo"} {
		if _, ok := mcpserver.CTOOpByName(name); ok {
			t.Errorf("retired operation %s is exposed", name)
		}
		if _, ok := protocol.CTOOperatorMethods()[name]; ok {
			t.Errorf("retired owner method %s is exposed", name)
		}
	}
	if _, ok := mcpserver.CTOActionFor("graph_change", "undo"); ok {
		t.Error("graph undo action is exposed")
	}
}
