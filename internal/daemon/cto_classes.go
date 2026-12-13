package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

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
		ctoRead:  "cto_owner_items_find cto_ops_list agent_sessions_find agent_machines_find agent_machine_log agent_projects_find agent_workers_find agent_messages_find agent_graph_read agent_settings_read agent_mcp_servers_find agent_worker_profiles_find agent_owner_words_find projects_layout agent_protected_providers_get",
		ctoTalk:  "cto_placement_memory cto_ui_show agent_message_send agent_message_reply agent_message_withdraw agent_note_write agent_notes_find agent_step_report agent_protected_providers_set agent_worker_profile_add agent_worker_profile_remove",
		ctoMinor: "graph_change session_change worker_change answer mcp_change mcp_call settings_change project_change cto_new sessions_archive",
	} {
		for _, name := range strings.Fields(names) {
			out[name] = class
		}
	}
	return out
}()

// ctoClassOf maps the shared action class to the daemon's class.
func ctoClassOf(class mcpserver.CTOActionClass) ctoToolClass {
	if class == mcpserver.CTOActionOwnerOnly {
		return ctoOwnerOnly
	}
	return ctoMinor
}

// ctoResolved is one CTO call resolved once: the original tool for the audit,
// the concrete daemon call, its arguments, and its class.
type ctoResolved struct {
	Tool     string
	Concrete string
	Args     json.RawMessage
	Raw      json.RawMessage
	Class    ctoToolClass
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

	if field := mcpserver.CTOActionField(name); field != "" {
		value, exists := fields[field]
		if !exists {
			return "", fmt.Errorf("%s needs %s", name, field)
		}
		var action string
		if json.Unmarshal(value, &action) != nil {
			return "", errors.New("bad CTO action")
		}
		spec, ok := mcpserver.CTOActionFor(name, action)
		if !ok {
			return "", fmt.Errorf("unknown %s %s %q", name, field, action)
		}
		for f, allowed := range spec.Enums {
			value, exists := fields[f]
			if !exists {
				continue
			}
			var got string
			if json.Unmarshal(value, &got) != nil {
				return "", errors.New("bad CTO action")
			}
			found := false
			for _, a := range allowed {
				found = found || a == got
			}
			if !found {
				return "", fmt.Errorf("unknown %s %s %q", name, f, got)
			}
		}
		class = ctoClassOf(spec.Class)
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
	field := mcpserver.CTOActionField(name)
	if field == "" {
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
	spec, ok := mcpserver.CTOActionFor(name, action)
	if !ok {
		return "", nil, "", fmt.Errorf("unknown %s %q", field, action)
	}
	concrete := spec.Concrete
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
	// The direct agent tools store the same owner values. They cannot carry a
	// quote, so the CTO uses the merged settings_change area for these.
	"agent_protected_providers_set": true, "agent_worker_profile_add": true, "agent_worker_profile_remove": true,
}

// ctoOwnerValueAction says whether this resolved call writes an owner-only value.
func ctoOwnerValueAction(concrete string, args json.RawMessage) bool {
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

// routeCTOTool resolves a CTO call once, refuses an owner-only action without
// the owner's verified words, and runs the resolved concrete call. Nothing is
// stored on a refusal (decision 0165).
func routeCTOTool(ctx context.Context, name string, raw json.RawMessage, run func(context.Context, ctoResolved) (any, error)) (any, error) {
	class, err := ctoClass(name, raw)
	if err != nil {
		return nil, err
	}
	concrete, args, _, err := ctoConcreteCall(name, raw)
	if err != nil {
		return nil, err
	}
	call := ctoResolved{Tool: name, Concrete: concrete, Args: args, Raw: raw, Class: class}
	if direct, ok := ctoDirectSettingsTools[name]; ok {
		call.Concrete, call.Args = direct, raw
	}
	if class == ctoOwnerOnly || ctoOwnerValueAction(call.Concrete, call.Args) {
		if verifiedWords(ctx) == "" {
			return nil, errOwnerWordsNeeded(name, raw)
		}
	}
	return run(ctx, call)
}
