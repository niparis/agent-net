package mcpserver

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/niparis/agent-net/internal/authority"
)

// CTOActionClass is the authority class of one routed CTO action.
type CTOActionClass string

const (
	CTOActionMinor     CTOActionClass = "minor"
	CTOActionOwnerOnly CTOActionClass = "owner_only"
)

// CTOActionSpec is one action of a merged CTO change tool. It is the one table
// for the routing field, the concrete daemon call, the authority class, and the
// fields, values and required names of that action. The advertised schema comes
// from the catalog; this table says how one action narrows it.
type CTOActionSpec struct {
	Tool     string
	Field    string // the selector: action, kind or area
	Action   string // the selector value
	Concrete string // the daemon call that runs it
	Class    CTOActionClass
	Fields   []string            // allowed besides the selector, reason and owner_words
	Required []string            // required for a typed call; a concrete call checks none
	Enums    map[string][]string // action-specific narrowing of a catalog enum
	Hidden   bool                // op tier only: not in the typed tool's schema
}

// ctoActionFields names the routing field of each merged tool.
var ctoActionFields = map[string]string{
	"graph_change":    "action",
	"session_change":  "action",
	"worker_change":   "action",
	"answer":          "kind",
	"mcp_change":      "action",
	"settings_change": "area",
	"project_change":  "action",
}

// ctoNodeSettings are the node settings graph_change settings_set accepts.
var ctoNodeSettings = []string{
	"tests_before_merge", "merge_authority", "worker_sandbox", "judge_consumers",
	"deploy_rule", "autonomy", "loop_every", "loop_prompt", "loop_mode",
	"loop_plan", "work_mode", "wake_on_message",
}

var ctoActionSpecs = func() []CTOActionSpec {
	var out []CTOActionSpec
	add := func(tool, action, concrete string, fields []string, required ...string) {
		class := CTOActionMinor
		if authority.NeedsOwnerWords(concrete) {
			class = CTOActionOwnerOnly
		}
		out = append(out, CTOActionSpec{
			Tool: tool, Field: ctoActionFields[tool], Action: action,
			Concrete: concrete, Class: class, Fields: fields, Required: required,
		})
	}
	addAnswer := func(action, concrete string, fields, actions []string, required ...string) {
		add("answer", action, concrete, fields, required...)
		out[len(out)-1].Enums = map[string][]string{"action": actions}
	}

	add("graph_change", "charter_set", "charter_set", []string{"ref", "level", "node", "attr", "value"})
	add("graph_change", "node_add", "node_add", []string{"name"})
	add("graph_change", "node_remove", "node_remove", []string{"name"}, "name")
	add("graph_change", "edge_set", "edge_set", []string{"from", "to", "kind", "rule"})
	add("graph_change", "edge_remove", "edge_remove", []string{"from", "to", "kind"})
	add("graph_change", "settings_set", "node_settings_set", []string{"ref", "node", "setting", "value"})
	out[len(out)-1].Enums = map[string][]string{"setting": ctoNodeSettings}
	add("graph_change", "undo", "graph_undo", []string{"id"})
	add("graph_change", "repo_create", "repo_create", []string{"name", "role"}, "name")
	add("graph_change", "repo_archive", "repo_archive", []string{"ref"}, "ref")
	add("graph_change", "agent_create", "agent_create", []string{"name", "role"}, "name")
	add("graph_change", "agent_tombstone", "agent_tombstone", []string{"ref"}, "ref")
	add("graph_change", "lead_set", "lead_set", []string{"ref", "lead"}, "ref")
	add("graph_change", "scope_set", "scope_set", []string{"node", "kind", "to", "value"}, "node", "kind", "to")
	add("graph_change", "scope_remove", "scope_remove", []string{"node", "kind", "to", "value"}, "node", "kind", "to")

	add("session_change", "rename", "session_rename", []string{"session_id", "name"})
	add("session_change", "replace", "session_replace", []string{"old_session", "new_session"}, "old_session", "new_session")
	add("session_change", "trust", "session_trust", []string{"session_id", "on", "project", "path", "node_id"})
	add("session_change", "mcp_servers", "folder_mcp", []string{"project", "path", "node_id", "mcp_servers"}, "mcp_servers")
	add("session_change", "session_start", "session_start", []string{"agent_id", "name", "project", "path", "node_id", "harness", "model", "folder", "branch", "first_message", "create", "trust", "mcp_servers"})
	add("session_change", "merger_start", "merger_start", []string{"project", "node_id", "harness", "model"}, "project")
	add("session_change", "merger_stop", "merger_stop", []string{"project", "node_id"}, "project")
	add("session_change", "stop", "session_stop", []string{"session_id"}, "session_id")
	add("session_change", "resume", "session_resume", []string{"session_id", "trust"}, "session_id")
	add("session_change", "restart", "session_restart", []string{"session_id", "trust"}, "session_id")

	add("worker_change", "start", "worker_start", []string{"project", "base", "continue", "task", "isolation", "mcp_servers", "auto_continue", "fixes", "fixes_severity"})
	add("worker_change", "stop", "worker_stop", []string{"session"})

	addAnswer("held", "held_answer", []string{"message_id", "action"}, []string{"a", "A", "r", "R"}, "message_id", "action")
	addAnswer("outcome", "outcome_overrule", []string{"reply_id", "action"}, []string{"let_stand", "overrule"}, "reply_id", "action")

	add("mcp_change", "add", "mcp_add", []string{"server", "on"}, "server")
	add("mcp_change", "remove", "mcp_remove", []string{"name"}, "name")
	add("mcp_change", "test", "mcp_test", []string{"name"}, "name")
	add("mcp_change", "enable", "mcp_enable", []string{"name", "enabled"}, "name", "enabled")

	add("settings_change", "values_write", "settings_values_write", []string{"changes"}, "changes")
	add("settings_change", "values_undo", "settings_values_undo", []string{"revision"}, "revision")
	add("settings_change", "operator", "owner_operation", []string{"method", "arguments"}, "method", "arguments")
	out[len(out)-1].Hidden = true
	add("settings_change", "worker_profile_add", "worker_profile_add", []string{"name", "harness", "model", "effort"})
	add("settings_change", "worker_profile_remove", "worker_profile_remove", []string{"name"})
	add("settings_change", "worker_providers", "worker_providers_set", []string{"providers"})
	add("settings_change", "protected_providers", "protected_providers_set", []string{"protected_providers"})
	add("settings_change", "score", "score_set", []string{"model", "score"}, "model")
	add("settings_change", "integrations", "integrations_set", []string{"peer_messages", "codex_tools", "policy_hook", "needs_hook", "workers_mod", "quota_axi"})
	add("settings_change", "notifications", "notification_settings", []string{"disabled"}, "disabled")
	add("settings_change", "cto", "cto_settings", []string{"title", "harness", "model"})
	add("settings_change", "machine_name", "node_rename", []string{"node_id", "name"})
	add("settings_change", "machine_remove", "machine_remove", []string{"node_id"}, "node_id")
	add("settings_change", "machine_rotate", "machine_rotate", []string{"node_id"}, "node_id")
	add("settings_change", "invite", "invite", nil)
	add("settings_change", "process_stop", "process_stop", []string{"node_id", "pids"})

	add("project_change", "add", "project_add", []string{"node_id", "paths", "dir", "scan", "depth", "dry_run"})
	add("project_change", "remove", "project_remove", []string{"name", "path", "node_id"})
	add("project_change", "display", "project_display_set", []string{"project", "name"})
	add("project_change", "create", "project_create", []string{"agent_id", "name", "path", "node_id", "harness", "model", "folder", "branch", "first_message", "mcp_servers", "remote"}, "path")

	return out
}()

// CTOActionSpecs returns every routed CTO action.
func CTOActionSpecs() []CTOActionSpec {
	return append([]CTOActionSpec(nil), ctoActionSpecs...)
}

// CTOActionFor finds one action of a merged tool.
func CTOActionFor(tool, action string) (CTOActionSpec, bool) {
	for _, spec := range ctoActionSpecs {
		if spec.Tool == tool && spec.Action == action {
			return spec, true
		}
	}
	return CTOActionSpec{}, false
}

// CTOActionByConcrete finds the action that runs a concrete daemon call.
func CTOActionByConcrete(name string) (CTOActionSpec, bool) {
	for _, spec := range ctoActionSpecs {
		if spec.Concrete == name {
			return spec, true
		}
	}
	return CTOActionSpec{}, false
}

// CTOActionField is the routing field of a merged tool, or empty.
func CTOActionField(tool string) string {
	return ctoActionFields[tool]
}

// IsCTOConcreteTool reports whether name is an internal concrete change tool.
// The names are not exposed in the MCP tool list; they serve validation only.
func IsCTOConcreteTool(name string) bool {
	_, ok := CTOActionByConcrete(name)
	return ok
}

// validateCTOActionSpec checks one action's arguments: the catalog schema
// checks types and values, and this action's allowed, required and enum fields
// narrow it. A concrete call gets its selector added before the schema check.
func validateCTOActionSpec(schema json.RawMessage, spec CTOActionSpec, args map[string]any, typed bool) error {
	allowed := map[string]bool{"reason": true, "owner_words": true}
	if typed {
		allowed[spec.Field] = true
	}
	for _, name := range spec.Fields {
		allowed[name] = true
	}
	for name := range args {
		if !allowed[name] {
			return fmt.Errorf("field %q is not valid for %s action %q; example: %s", name, spec.Tool, spec.Action, actionExampleFor(spec.Tool, spec.Action))
		}
	}
	check := make(map[string]any, len(args)+1)
	for name, value := range args {
		// reason and owner_words are routing metadata: the daemon strips them
		// before a concrete call, and every merged tool takes them.
		if name != "reason" && name != "owner_words" {
			check[name] = value
		}
	}
	if !typed {
		check[spec.Field] = spec.Action
	}
	resolved, err := resolveCTOSchema(schema)
	if err != nil {
		return err
	}
	if err := resolved.Validate(check); err != nil {
		return fmt.Errorf("invalid %s action %q: %w; example: %s", spec.Tool, spec.Action, err, actionExampleFor(spec.Tool, spec.Action))
	}
	for name, values := range spec.Enums {
		value, ok := args[name].(string)
		if !ok {
			continue
		}
		found := false
		for _, allowed := range values {
			found = found || allowed == value
		}
		if !found {
			return fmt.Errorf("unknown %s %s %q; example: %s", spec.Tool, name, value, actionExampleFor(spec.Tool, spec.Action))
		}
	}
	if !typed {
		return nil
	}
	for _, name := range spec.Required {
		if value, ok := args[name]; !ok || value == nil {
			return fmt.Errorf("%s requires %s; example: %s", spec.Action, name, actionExampleFor(spec.Tool, spec.Action))
		}
	}
	return validateCTOActionShape(spec, args)
}

// resolveCTOSchema resolves one schema with no external references.
func resolveCTOSchema(raw []byte) (*jsonschema.Resolved, error) {
	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, err
	}
	return schema.Resolve(nil)
}

// validateCTOActionShape checks what a JSON schema cannot: which of two
// alternative targets an action needs, and a list that must not be empty.
func validateCTOActionShape(spec CTOActionSpec, args map[string]any) error {
	example := actionExampleFor(spec.Tool, spec.Action)
	switch spec.Tool {
	case "session_change":
		switch spec.Action {
		case "mcp_servers":
			if nonempty(args["project"]) == nonempty(args["path"]) {
				return fmt.Errorf("mcp_servers needs exactly one of project or path, and approve or disable; example: %s", example)
			}
		case "trust":
			hasSession := nonempty(args["session_id"])
			hasFolder := nonempty(args["project"]) || nonempty(args["path"])
			bothFolders := nonempty(args["project"]) && nonempty(args["path"])
			if hasSession == hasFolder || bothFolders {
				return fmt.Errorf("trust needs either session_id with on, or exactly one of project or path; example: %s", example)
			}
			if hasSession {
				if _, ok := args["on"]; !ok {
					return fmt.Errorf("trust needs either session_id with on, or exactly one of project or path; example: %s", example)
				}
			}
		case "session_start":
			if strings.TrimSpace(stringValue(args["project"])) == "" && strings.TrimSpace(stringValue(args["path"])) == "" {
				return fmt.Errorf("session_start needs a nonempty project or path; example: %s", example)
			}
		}
	case "worker_change":
		if spec.Action == "start" {
			continuing := strings.TrimSpace(stringValue(args["continue"])) != ""
			if continuing && (strings.TrimSpace(stringValue(args["machine"])) != "" || strings.TrimSpace(stringValue(args["base"])) != "" || strings.TrimSpace(stringValue(args["isolation"])) != "") {
				return fmt.Errorf("worker continuation cannot set machine, base or isolation; example: %s", example)
			}
			if !continuing && (strings.TrimSpace(stringValue(args["project"])) == "" || strings.TrimSpace(stringValue(args["task"])) == "") {
				return fmt.Errorf("worker start needs project and task; example: %s", example)
			}
		}
	case "settings_change":
		if spec.Action == "process_stop" {
			// The machine is always named: a stop never defaults to this machine.
			if pids, _ := args["pids"].([]any); !nonempty(args["node_id"]) || len(pids) == 0 {
				return fmt.Errorf("process_stop needs node_id and a nonempty pids list; example: %s", example)
			}
		}
	}
	return nil
}
