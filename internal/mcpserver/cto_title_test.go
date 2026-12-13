package mcpserver

import (
	"context"
	"testing"
)

// The CTO changes the title on the owner's instruction, like the TUI form.
func TestCTOSettingsToolAcceptsTitle(t *testing.T) {
	cs := ctoTestSession(t)
	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range list.Tools {
		if tool.Name != "settings_change" {
			continue
		}
		props, _ := ctoToolSchema(t, tool)
		field, ok := props["title"]
		if !ok {
			t.Fatal("settings_change has no title field")
		}
		if field["type"] != "string" {
			t.Fatalf("title field = %+v", field)
		}
		return
	}
	t.Fatal("settings_change tool is missing")
}
