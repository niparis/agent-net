package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

var ctoV2Tools = map[string]bool{
	"sessions_archive": true,
	"graph_change":     true, "session_change": true, "worker_change": true,
	"cto_ui_show": true, "cto_placement_memory": true, "cto_owner_items_find": true,
	"answer": true, "mcp_change": true,
	"settings_change": true, "project_change": true, "mcp_call": true, "cto_new": true,
}

// ValidateCTOActionSchema validates the selected action of a merged CTO tool
// against the catalog schema and the one action table. Semantic and state
// validation remain daemon owned.
func ValidateCTOActionSchema(tool string, raw json.RawMessage) error {
	var args map[string]any
	if err := json.Unmarshal(raw, &args); err != nil || args == nil {
		return fmt.Errorf("arguments must be an object; example: %s", actionExample(tool))
	}
	selector := CTOActionField(tool)
	if selector == "" {
		return fmt.Errorf("unknown CTO tool %q", tool)
	}
	action, _ := args[selector].(string)
	if action == "" {
		return fmt.Errorf("%s is required; example: %s", selector, actionExample(tool))
	}
	spec, ok := CTOActionFor(tool, action)
	if !ok || spec.Hidden {
		return fmt.Errorf("unknown %s action %q; example: %s", tool, action, actionExample(tool))
	}
	return validateCTOActionSpec(ctoCatalogTools[tool].InputSchema, spec, args, true)
}

func stringValue(v any) string { s, _ := v.(string); return s }

func actionExample(tool string) string {
	switch tool {
	case "graph_change":
		return `{"action":"node_add","name":"example"}`
	case "session_change":
		return `{"action":"session_start","project":"example"}`
	case "worker_change":
		return `{"action":"start","project":"example","task":"Describe the work"}`
	case "answer":
		return `{"kind":"held","message_id":"message-id","action":"a"}`
	case "mcp_change":
		return `{"action":"add","server":{"name":"example","transport":"stdio","command":"/path/to/server"}}`
	case "settings_change":
		return `{"area":"notifications","disabled":true}`
	case "project_change":
		return `{"action":"create","path":"~/project"}`
	default:
		return `{"action":"show"}`
	}
}

func actionExampleFor(tool, action string) string {
	switch tool {
	case "graph_change":
		switch action {
		case "scope_set":
			return `{"action":"scope_set","node":"agent-id","kind":"merge","to":"repo:repo-name","value":"note"}`
		case "scope_remove":
			return `{"action":"scope_remove","node":"agent-id","kind":"merge","to":"repo:repo-name"}`
		}
	case "answer":
		if action == "outcome" {
			return `{"kind":"outcome","reply_id":"message-id","action":"let_stand"}`
		}
	case "session_change":
		if action == "trust" {
			return `{"action":"trust","project":"example","node_id":"machine-id"}`
		}
	case "settings_change":
		if action == "process_stop" {
			return `{"area":"process_stop","node_id":"machine-id","pids":[1234,5678]}`
		}
	case "mcp_change":
		switch action {
		case "remove", "test":
			return `{"action":"` + action + `","name":"server-name"}`
		case "enable":
			return `{"action":"enable","name":"server-name","enabled":true}`
		}
	}
	return actionExample(tool)
}

func nonempty(v any) bool { s, ok := v.(string); return ok && strings.TrimSpace(s) != "" }

func addCTOV2Tools(s *mcp.Server, call Caller, addTool ctoToolAdder) {
	for _, entry := range toolcatalog.ForRole(toolcatalog.RoleCTO) {
		if !ctoV2Tools[entry.Name] {
			continue
		}
		var input any
		_ = json.Unmarshal(entry.InputSchema, &input)
		tool := &mcp.Tool{Name: entry.Name, Description: entry.Description, InputSchema: input}
		name := entry.Name
		addTool(tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			args := req.Params.Arguments
			if name == "graph_change" || name == "session_change" || name == "worker_change" || name == "answer" || name == "mcp_change" || name == "settings_change" || name == "project_change" {
				if err := ValidateCTOActionSchema(name, args); err != nil {
					return v2Error(err), nil
				}
			} else if name == "mcp_call" || name == "cto_new" || name == "sessions_archive" {
				if err := validateCTOCatalogInput(entry.InputSchema, args); err != nil {
					return v2Error(fmt.Errorf("invalid arguments: %w; example: %s", err, `{"server":"example","tool":"list","arguments":{}}`)), nil
				}
			} else if name == "cto_ui_show" || name == "cto_placement_memory" {
				if err := validateCTOCatalogInput(entry.InputSchema, args); err != nil {
					return v2Error(err), nil
				}
			} else if name == "cto_owner_items_find" {
				if err := validateCTOCatalogInput(entry.InputSchema, args); err != nil {
					return v2Error(err), nil
				}
				var q map[string]any
				if json.Unmarshal(args, &q) != nil {
					return v2Error(fmt.Errorf("arguments must be an object")), nil
				}
				// The daemon pages owner items by offset; the cursor is that offset.
				legacy := map[string]any{"id": q["id"], "kind": q["kind"], "limit": q["limit"]}
				if cursor := stringValue(q["cursor"]); cursor != "" {
					off, err := strconv.Atoi(cursor)
					if err != nil || off < 0 {
						return v2Error(fmt.Errorf("cursor must be a nonnegative offset; example: {\"cursor\":\"25\"}")), nil
					}
					legacy["offset"] = off
				}
				args, _ = json.Marshal(legacy)
			}
			raw, err := call(ctx, name, args)
			if err != nil {
				return v2Error(err), nil
			}
			var value any
			if json.Unmarshal(raw, &value) != nil {
				value = string(raw)
			}
			if name == "sessions_archive" || name == "answer" || name == "mcp_change" || name == "settings_change" || name == "project_change" || name == "mcp_call" || name == "cto_new" || name == "graph_change" || name == "session_change" || name == "worker_change" {
				value = normalizeCTOResult(value)
			}
			if name == "cto_ui_show" {
				shown := true
				if message, ok := value.(string); ok && message == "no TUI open" {
					shown = false
				}
				value = map[string]any{"shown": shown}
			}
			if name == "cto_owner_items_find" {
				value = normalizeOwnerItemsOutput(value)
			}
			return catalogResult(name, value)
		})
	}
}

// normalizeCTOResult wraps a change result in the catalog's action envelope.
func normalizeCTOResult(value any) any {
	if m, ok := value.(map[string]any); ok {
		if _, hasState := m["state"]; hasState {
			// Owner operations can return domain state (an open ask or a ready
			// plan). Only an actual action envelope bypasses wrapping; otherwise
			// closed output-schema pruning would discard the object's other fields.
			envelope := true
			for key := range m {
				if key != "state" && key != "result" {
					envelope = false
					break
				}
			}
			if envelope {
				return m
			}
		}
	}
	result := map[string]any{"state": "completed"}
	if s, ok := value.(string); ok {
		result["result"] = map[string]any{"summary": s, "data": s}
	} else {
		result["result"] = map[string]any{"summary": "Action completed.", "data": value}
	}
	return result
}

func validateCTOCatalogInput(raw, args json.RawMessage) error {
	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		return err
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		return err
	}
	var value any
	if err := json.Unmarshal(args, &value); err != nil {
		return fmt.Errorf("arguments must be an object")
	}
	if err := resolved.Validate(value); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

func v2Error(err error) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}
}

func normalizeOwnerItemsOutput(value any) any {
	m, _ := value.(map[string]any)
	if m == nil {
		return map[string]any{"items": []any{}, "total": 0}
	}
	if id, ok := m["id"].(string); ok {
		item := map[string]any{"id": id, "tool": ownerItemText(m["tool"]), "action": ownerItemText(m["action"]),
			"status": ownerItemText(m["status"]), "reason": ownerItemText(m["reason"]), "created": ownerItemText(m["created_at"])}
		// A permission proposal row names its own kind and answer call.
		for _, key := range []string{"kind", "from", "summary", "options", "answer"} {
			if v, ok := m[key]; ok {
				item[key] = v
			}
		}
		normalizeOwnerItem(item)
		return map[string]any{"items": []any{item}, "total": 1, "note": m["note"]}
	}
	if items, ok := m["items"].([]any); ok {
		for _, item := range items {
			row, _ := item.(map[string]any)
			if row == nil {
				continue
			}
			normalizeOwnerItem(row)
		}
		result := map[string]any{"items": items, "total": m["total"]}
		if next, ok := m["next"].(float64); ok {
			result["next_cursor"] = strconv.Itoa(int(next))
		}
		if note, ok := m["note"]; ok {
			result["note"] = note
		}
		return result
	}
	return map[string]any{"items": []any{}, "total": 0}
}

// normalizeOwnerItem fills every field the catalog schema requires. A row
// stored before action or reason existed must not fail the whole list.
func normalizeOwnerItem(row map[string]any) {
	for _, field := range []string{"id", "tool", "action", "status", "reason", "created", "kind", "from", "summary", "answer"} {
		row[field] = ownerItemText(row[field])
	}
	if row["summary"] == "" {
		row["summary"] = row["reason"]
	}
	switch options := row["options"].(type) {
	case []any:
	case []string:
		list := make([]any, len(options))
		for i, option := range options {
			list[i] = option
		}
		row["options"] = list
	default:
		row["options"] = []any{"approve", "decline"}
	}
}

// ownerItemText keeps an owner item field a string even when a row has none.
func ownerItemText(v any) string {
	s, _ := v.(string)
	return s
}
