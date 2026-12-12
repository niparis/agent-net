package daemon

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/niparis/agent-net/internal/mcpserver"
)

// ctoOwnerWordsFieldDescription is the wording every CTO owner_words field
// uses. The daemon checks the quote; the schema says what to quote.
const ctoOwnerWordsFieldDescription = "Owner's exact words asking for this"

// advertisedCTOProperties lists the input fields of each tool the CTO sees.
func advertisedCTOProperties(t *testing.T) map[string]map[string]map[string]any {
	t.Helper()
	ctx := context.Background()
	a, b := mcp.NewInMemoryTransports()
	ss, err := mcpserver.NewCTO(nil, "test").Connect(ctx, a, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	listed, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]map[string]any{}
	for _, tool := range listed.Tools {
		raw, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var schema struct {
			Properties map[string]map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatalf("%s: %v", tool.Name, err)
		}
		out[tool.Name] = schema.Properties
	}
	return out
}

// ownerValueRoutes maps each owner-value action to the CTO tools that reach it
// through a merged action field. A direct agent tool is not a route: it cannot
// carry a quote, so the CTO uses the merged settings_change area instead (see
// TestCTODirectSettingsToolsNeedOwnerWords).
func ownerValueRoutes() map[string]map[string]bool {
	routes := map[string]map[string]bool{}
	add := func(action, tool string) {
		if routes[action] == nil {
			routes[action] = map[string]bool{}
		}
		routes[action][tool] = true
	}
	for tool, actions := range ctoChangeActions {
		for _, concrete := range actions {
			if ctoOwnerValueActions[concrete] {
				add(concrete, tool)
			}
		}
	}
	for _, op := range mcpserver.CTOOps() {
		if op.Method != "" && ctoOwnerValueActions[op.Method] {
			add(op.Method, "cto_op")
		}
	}
	return routes
}

// Every owner-value action has a CTO tool route, and that tool advertises
// owner_words. Without the field the gate refuses a value the CTO can never set.
func TestCTOOwnerValueActionsAdvertiseOwnerWords(t *testing.T) {
	props := advertisedCTOProperties(t)
	routes := ownerValueRoutes()
	for action := range ctoOwnerValueActions {
		if _, direct := ctoToolClasses[action]; direct {
			continue
		}
		tools := routes[action]
		if len(tools) == 0 {
			t.Errorf("%s: no CTO tool routes to this owner-value action", action)
			continue
		}
		for tool := range tools {
			field, ok := props[tool]["owner_words"]
			if !ok {
				t.Errorf("%s routes %s but does not advertise owner_words", tool, action)
				continue
			}
			if got := field["description"]; got != ctoOwnerWordsFieldDescription {
				t.Errorf("%s owner_words description = %q, want %q", tool, got, ctoOwnerWordsFieldDescription)
			}
		}
	}
}

// Every CTO tool that takes owner_words next to reason advertises the field.
func TestCTOWordsToolsAdvertiseOwnerWords(t *testing.T) {
	props := advertisedCTOProperties(t)
	for tool := range ctoWordsTools {
		field, ok := props[tool]["owner_words"]
		if !ok {
			t.Errorf("%s does not advertise owner_words", tool)
			continue
		}
		if got := field["description"]; got != ctoOwnerWordsFieldDescription {
			t.Errorf("%s owner_words description = %q, want %q", tool, got, ctoOwnerWordsFieldDescription)
		}
	}
}
