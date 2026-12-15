package gateway

import (
	"encoding/json"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// agent_sessions_find carries the session's mode and the owner's display name
// for its project, in a list and in its single-session read, as the reference
// documents them. The test reads the JSON an agent gets, not the Go struct.
func TestSessionReadsCarryModeAndProjectDisplayName(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	node, _, err := s.CreateNode("research", "linux")
	if err != nil {
		t.Fatal(err)
	}
	sid, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "bg", Cwd: "/w/housing",
		Mode: protocol.ModeBackground, Model: "claude-opus-5-5", Repo: protocol.RepoInfo{Root: "/w/housing", Project: "housing"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetProjectDisplayName("housing", "Housing"); err != nil {
		t.Fatal(err)
	}
	page, err := s.FindSessions(protocol.SessionsFindRequest{Online: "any"})
	if err != nil {
		t.Fatal(err)
	}
	checkOutput(t, "agent_sessions_find", page)
	if len(page.Items) != 1 {
		t.Fatalf("rows = %+v", page.Items)
	}
	assertSessionJSONFields(t, "agent_sessions_find", page.Items[0])

	one, err := s.FindSessions(protocol.SessionsFindRequest{Session: sid})
	if err != nil || len(one.Items) != 1 {
		t.Fatalf("single session read: %+v %v", one, err)
	}
	checkOutput(t, "agent_sessions_find", one)
	assertSessionJSONFields(t, "agent_sessions_find", one.Items[0])
}

func assertSessionJSONFields(t *testing.T, tool string, row protocol.SessionRow) {
	t.Helper()
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["mode"] != protocol.ModeBackground || fields["project_display_name"] != "Housing" {
		t.Fatalf("%s row lacks mode or project_display_name: %s", tool, raw)
	}
}
