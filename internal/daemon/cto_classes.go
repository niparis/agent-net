package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/niparis/agent-net/internal/authority"
	"github.com/niparis/agent-net/internal/mcpserver"
	"github.com/niparis/agent-net/internal/protocol"
)

type ctoToolClass string

const (
	ctoRead  ctoToolClass = "read"
	ctoTalk  ctoToolClass = "talk"
	ctoMinor ctoToolClass = "minor"
	// ctoOwnerOnly runs at once on the owner's verified words and is refused
	// without them.
	ctoOwnerOnly ctoToolClass = "owner_only"
)

// Every CTO entry point is listed here. Unknown tools and actions fail closed.
// Reads must have an ordinary-agent source or be the CTO's own timeline.
var ctoToolClasses = func() map[string]ctoToolClass {
	out := map[string]ctoToolClass{}
	for class, names := range map[ctoToolClass]string{
		ctoRead:  "cto_owner_items_find cto_ops_list agent_sessions_find agent_machines_find agent_machine_log agent_projects_find agent_workers_find agent_messages_find agent_graph_read agent_settings_read agent_mcp_servers_find agent_worker_profiles_find agent_owner_judgments_find agent_owner_words_find projects_layout agent_protected_providers_get",
		ctoTalk:  "cto_placement_memory cto_standing_orders cto_ui_show agent_message_send agent_message_reply agent_message_withdraw agent_owner_judgment_record agent_note_write agent_notes_find agent_step_report agent_protected_providers_set agent_worker_profile_add agent_worker_profile_remove",
		ctoMinor: "graph_change session_change worker_change answer mcp_change mcp_call settings_change project_change cto_new sessions_archive judgment_add skill_archive skills",
	} {
		for _, name := range strings.Fields(names) {
			out[name] = class
		}
	}
	return out
}()

// ctoActionField names the routing field of each merged action tool.
var ctoActionField = map[string]string{
	"graph_change":    "action",
	"session_change":  "action",
	"worker_change":   "action",
	"answer":          "kind",
	"mcp_change":      "action",
	"settings_change": "area",
	"project_change":  "action",
	"skill_archive":   "action",
	"skills":          "action",
}

// ctoChangeActions maps a merged action to the concrete daemon call that runs
// it. The concrete calls keep their own schemas, authority checks and audit.
var ctoChangeActions = map[string]map[string]string{
	"graph_change": {
		"charter_set": "charter_set", "node_add": "node_add", "node_remove": "node_remove",
		"edge_set": "edge_set", "edge_remove": "edge_remove", "settings_set": "node_settings_set",
		"undo": "graph_undo", "repo_create": "repo_create", "repo_archive": "repo_archive", "agent_create": "agent_create", "agent_tombstone": "agent_tombstone",
		"lead_set": "lead_set", "team_create": "team_create", "team_rename": "team_rename", "team_purpose": "team_purpose", "team_charter": "team_charter", "team_archive": "team_archive", "team_member_add": "team_member_add", "team_member_remove": "team_member_remove",
		"scope_set": "scope_set", "scope_remove": "scope_remove",
	},
	"session_change": {"rename": "session_rename", "replace": "session_replace", "trust": "session_trust", "mcp_servers": "folder_mcp", "session_start": "session_start", "merger_start": "merger_start", "merger_stop": "merger_stop", "stop": "session_stop", "resume": "session_resume", "restart": "session_restart"},
	"worker_change":  {"start": "worker_start", "stop": "worker_stop"},
	"answer":         {"held": "held_answer", "outcome": "outcome_overrule"},
	"mcp_change":     {"add": "mcp_add", "remove": "mcp_remove", "test": "mcp_test", "enable": "mcp_enable", "app_ask": "apps.ask", "apps_list": "apps.list", "app_grant": "apps.grant", "app_ungrant": "apps.ungrant", "app_rename": "apps.rename", "app_revoke": "apps.revoke", "public_status": "apps.public.status", "public_on": "apps.public.on", "public_off": "apps.public.off"},
	"settings_change": {
		"values_write": "settings_values_write", "values_undo": "settings_values_undo", "operator": "owner_operation",
		"worker_profile_add": "worker_profile_add", "worker_profile_remove": "worker_profile_remove",
		"worker_providers": "worker_providers_set", "protected_providers": "protected_providers_set",
		"score": "score_set", "integrations": "integrations_set", "notifications": "notification_settings",
		"cto": "cto_settings", "playbook": "playbook_set", "machine_name": "node_rename", "machine_remove": "machine_remove", "machine_rotate": "machine_rotate",
		"invite": "invite", "onboarding": "onboarding_restart",
		"process_stop": "process_stop",
	},
	"project_change": {"add": "project_add", "remove": "project_remove", "display": "project_display_set", "create": "project_create"},
	"skill_archive": {
		"list": "skill_archive_list", "read": "skill_archive_read", "add": "skill_archive_add",
		"add_git": "skill_archive_add_git", "remove": "skill_archive_remove", "undo": "skill_archive_undo", "intake": "skill_archive_intake",
		"promote": "skill_archive_promote",
	},
	"skills": {"set": "skills_set", "effective": "skills_effective", "undo": "skills_undo"},
}

// ownerGate is the class of an owner-only action, read from the one never
// list: it runs only on the owner's verified words.
func ownerGate(name string) ctoToolClass {
	if authority.NeedsOwnerWords(name) {
		return ctoOwnerOnly
	}
	return ctoMinor
}

// Each routed mutation has an explicit authority class. Adding an action to
// the tool schema without classifying it here fails closed.
var ctoActionClasses = map[string]map[string]ctoToolClass{
	"graph_change": {
		"charter_set": ctoMinor, "node_add": ctoMinor, "node_remove": ownerGate("node_remove"),
		"edge_set": ctoMinor, "edge_remove": ctoMinor, "settings_set": ctoMinor,
		"undo": ctoMinor, "repo_create": ctoMinor, "repo_archive": ownerGate("repo_archive"),
		"agent_create": ctoMinor, "agent_tombstone": ownerGate("agent_tombstone"), "lead_set": ctoMinor,
		"team_create": ctoMinor, "team_rename": ctoMinor, "team_purpose": ctoMinor, "team_charter": ctoMinor, "team_archive": ctoMinor,
		"team_member_add": ctoMinor, "team_member_remove": ctoMinor,
		"scope_set": ctoMinor, "scope_remove": ctoMinor,
	},
	"session_change":  {"rename": ctoMinor, "replace": ctoMinor, "trust": ctoMinor, "mcp_servers": ctoMinor, "session_start": ctoMinor, "merger_start": ctoMinor, "merger_stop": ctoMinor, "stop": ctoMinor, "resume": ctoMinor, "restart": ctoMinor},
	"worker_change":   {"start": ctoMinor, "stop": ctoMinor},
	"answer":          {"held": ctoMinor, "outcome": ctoMinor},
	"mcp_change":      {"add": ctoMinor, "remove": ctoMinor, "test": ctoMinor, "enable": ctoMinor, "app_ask": ctoMinor, "apps_list": ctoRead, "app_grant": ctoMinor, "app_ungrant": ctoMinor, "app_rename": ctoMinor, "app_revoke": ctoMinor, "public_status": ctoRead, "public_on": ctoMinor, "public_off": ctoMinor},
	"settings_change": {"operator": ctoMinor, "values_write": ctoMinor, "values_undo": ctoMinor, "worker_profile_add": ctoMinor, "worker_profile_remove": ctoMinor, "worker_providers": ctoMinor, "protected_providers": ctoMinor, "score": ctoMinor, "integrations": ctoMinor, "notifications": ctoMinor, "cto": ctoMinor, "playbook": ctoMinor, "machine_name": ctoMinor, "machine_remove": ownerGate("machine_remove"), "machine_rotate": ownerGate("machine_rotate"), "invite": ctoMinor, "onboarding": ctoMinor, "process_stop": ctoMinor},
	"project_change":  {"add": ctoMinor, "remove": ctoMinor, "display": ctoMinor, "create": ctoMinor},
	"skill_archive":   {"list": ctoRead, "read": ctoRead, "add": ctoMinor, "add_git": ctoMinor, "remove": ctoMinor, "undo": ctoMinor, "intake": ctoMinor, "promote": ctoMinor},
	"skills":          {"set": ctoMinor, "effective": ctoRead, "undo": ctoMinor},
}

var ctoActions = map[string]map[string][]string{
	"graph_change":    {"action": {"charter_set", "node_add", "node_remove", "edge_set", "edge_remove", "settings_set", "undo", "repo_create", "repo_archive", "agent_create", "agent_tombstone", "team_create", "team_rename", "team_purpose", "team_charter", "team_archive", "team_member_add", "team_member_remove", "lead_set", "scope_set", "scope_remove"}},
	"session_change":  {"action": {"rename", "replace", "trust", "mcp_servers", "policy", "session_start", "merger_start", "merger_stop", "stop", "resume", "restart"}},
	"worker_change":   {"action": {"start", "stop"}},
	"answer":          {"kind": {"held", "outcome"}, "action": {"a", "A", "r", "R", "let_stand", "overrule"}},
	"mcp_change":      {"action": {"add", "remove", "test", "enable", "app_ask", "apps_list", "app_grant", "app_ungrant", "app_rename", "app_revoke", "public_status", "public_on", "public_off"}},
	"settings_change": {"area": {"operator", "values_write", "values_undo", "worker_profile_add", "worker_profile_remove", "worker_providers", "protected_providers", "score", "integrations", "notifications", "cto", "playbook", "machine_name", "machine_remove", "machine_rotate", "invite", "onboarding", "process_stop"}},
	"project_change":  {"action": {"add", "remove", "display", "create"}},
	"skill_archive":   {"action": {"list", "read", "add", "add_git", "remove", "undo", "intake", "promote"}},
	"skills":          {"action": {"set", "effective", "undo"}},
}

func ctoClass(name string, raw json.RawMessage) (ctoToolClass, error) {
	if name == "cto_op" {
		_, tool, args, err := ctoOpCall(raw)
		if err != nil {
			return "", err
		}
		return ctoClass(tool, args)
	}
	class, ok := ctoToolClasses[name]
	if !ok {
		return "", fmt.Errorf("unclassified CTO tool %q", name)
	}
	var fields map[string]json.RawMessage
	if len(raw) > 0 && json.Unmarshal(raw, &fields) != nil {
		return "", errors.New("bad CTO tool arguments")
	}

	field := ctoActionField[name]
	if field != "" {
		value, exists := fields[field]
		if !exists {
			return "", fmt.Errorf("%s needs %s", name, field)
		}
		var action string
		if json.Unmarshal(value, &action) != nil {
			return "", errors.New("bad CTO action")
		}
		actions, ok := ctoActions[name][field]
		if !ok {
			return "", fmt.Errorf("unknown %s %s %q", name, field, action)
		}
		found := false
		for _, a := range actions {
			found = found || a == action
		}
		if !found {
			return "", fmt.Errorf("unknown %s %s %q", name, field, action)
		}
	}
	for f, actions := range ctoActions[name] {
		if f == field {
			continue
		}
		value, exists := fields[f]
		if !exists {
			continue
		}
		var action string
		if json.Unmarshal(value, &action) != nil {
			return "", errors.New("bad CTO action")
		}
		found := false
		for _, a := range actions {
			found = found || a == action
		}
		if !found {
			return "", fmt.Errorf("unknown %s %s %q", name, f, action)
		}
	}
	if name == "answer" {
		var kind, action string
		_ = json.Unmarshal(fields["kind"], &kind)
		_ = json.Unmarshal(fields["action"], &action)
		switch kind {
		case "held":
			if action != "a" && action != "A" && action != "r" && action != "R" {
				return "", fmt.Errorf("unknown answer held action %q", action)
			}
		case "outcome":
			if action != "let_stand" && action != "overrule" {
				return "", fmt.Errorf("unknown answer outcome action %q", action)
			}
		}
	}

	if _, routed := ctoChangeActions[name]; routed {
		if _, classified := ctoActionClasses[name]; !classified {
			return "", fmt.Errorf("unclassified CTO actions for %q", name)
		}
	}
	if actions, ok := ctoActionClasses[name]; ok {
		var action string
		_ = json.Unmarshal(fields[field], &action)
		class, ok = actions[action]
		if !ok {
			return "", fmt.Errorf("unclassified %s %s %q", name, field, action)
		}
	}
	if name == "settings_change" && string(fields["area"]) == `"operator"` {
		var method string
		if json.Unmarshal(fields["method"], &method) != nil {
			return "", errors.New("operator needs method")
		}
		read, ok := protocol.CTOOperatorMethods()[method]
		if !ok {
			return "", fmt.Errorf("unclassified owner operation %q", method)
		}
		if read {
			class = ctoRead
		} else {
			class = ctoMinor
		}
	}
	return class, nil
}

// ctoConcreteCall turns a merged action call into the concrete daemon call.
func ctoConcreteCall(name string, raw json.RawMessage) (string, json.RawMessage, string, error) {
	field := ctoActionField[name]
	if field == "" {
		if _, ok := ctoChangeActions[name]; ok {
			return "", nil, "", fmt.Errorf("unknown CTO tool %q", name)
		}
		if _, ok := ctoToolClasses[name]; ok || mcpserver.IsCTOConcreteTool(name) {
			return name, raw, "", nil
		}
		return "", nil, "", fmt.Errorf("unknown CTO tool %q", name)
	}
	var fields map[string]json.RawMessage
	if len(raw) > 0 && string(raw) != "null" && json.Unmarshal(raw, &fields) != nil {
		return "", nil, "", errors.New("bad CTO tool arguments")
	}
	var action string
	if err := json.Unmarshal(fields[field], &action); err != nil || action == "" {
		return "", nil, "", fmt.Errorf("%s needs %s", name, field)
	}
	actions, ok := ctoChangeActions[name]
	if !ok {
		return name, raw, action, nil
	}
	concrete, ok := actions[action]
	if !ok {
		return "", nil, "", fmt.Errorf("unknown %s %q", field, action)
	}
	if concrete == "node_settings_set" {
		var ref struct {
			Kind string `json:"kind"`
		}
		if value, ok := fields["ref"]; ok && json.Unmarshal(value, &ref) == nil && ref.Kind == "team" {
			concrete = "team_settings_set"
		}
	}
	if name == "session_change" && action == "trust" && fields["session_id"] == nil && (fields["project"] != nil || fields["path"] != nil) {
		// A folder, not a session: Claude Code trust for a project or path.
		concrete = "folder_trust"
	}
	delete(fields, field)
	args, err := json.Marshal(fields)
	if err != nil {
		return "", nil, "", err
	}
	return concrete, args, action, nil
}

// routeCTOTool runs a CTO call at once. An owner-only action without the
// owner's verified words is refused, and nothing is stored (decision 0165).
// ctoOwnerValueActions are the CTO changes that write an owner-only value.
// They need the owner or his verified words, like a settings write, and the
// refusal comes before the action runs so it cannot start a listener, switch
// the CTO harness or test a profile first.
var ctoOwnerValueActions = map[string]bool{
	"protected_providers_set": true, "worker_providers_set": true, "score_set": true,
	"integrations_set": true, "cto_settings": true,
	"worker_floors_set": true, "worker_floors_reset": true,
	"worker_profile_add": true, "worker_profile_remove": true,
	"difficulty_set": true, "timezone_set": true,
	"apps.public.on": true, "apps.public.off": true, "apps.public.url": true, "apps.public.restore": true,
	// The direct agent tools store the same owner values. They cannot carry a
	// quote, so the CTO uses the merged settings_change area for these.
	"agent_protected_providers_set": true, "agent_worker_profile_add": true, "agent_worker_profile_remove": true,
}

// ctoOwnerValueAction says whether this call writes an owner-only value.
func ctoOwnerValueAction(name string, raw json.RawMessage) bool {
	concrete, args, _, err := ctoConcreteCall(name, raw)
	if err != nil {
		return false
	}
	if concrete == "owner_operation" {
		var p struct {
			Method string `json:"method"`
		}
		if json.Unmarshal(args, &p) != nil {
			return false
		}
		concrete = p.Method
	}
	return ctoOwnerValueActions[concrete]
}

// routeCTOTool runs a CTO call at once. An owner-only action without the
// owner's verified words is refused, and nothing is stored (decision 0165).
func routeCTOTool(ctx context.Context, name string, raw json.RawMessage, run func(context.Context, string, json.RawMessage) (any, error)) (any, error) {
	class, err := ctoClass(name, raw)
	if err != nil {
		return nil, err
	}
	if class == ctoOwnerOnly || ctoOwnerValueAction(name, raw) {
		if verifiedWords(ctx) == "" {
			return nil, errOwnerWordsNeeded(name, raw)
		}
	}
	return run(ctx, name, raw)
}

// isCTOGraphTool identifies the merged graph entry point.
func isCTOGraphTool(name string) bool {
	return name == "graph_change"
}
