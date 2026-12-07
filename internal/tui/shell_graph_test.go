package tui

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// The graph lists a node's sessions with their status in words. A session with
// a background task says so, and never shows the bare word "shell".
func TestGraphSessionListSaysBackgroundTask(t *testing.T) {
	m := newModel(120, 34)
	m.snap.Agents = []protocol.AgentView{
		{SessionID: "s_1", Harness: "claude", Online: true, Status: "shell", Profile: protocol.Profile{Name: "video"}},
	}
	n := protocol.Node{Name: "video", Sessions: []protocol.GraphSession{{ID: "s_1", Name: "video"}}}
	online, _, _ := m.graphLastingSessions(n)
	if len(online) != 1 {
		t.Fatalf("online sessions: %+v", online)
	}
	if want := "idle, background task"; online[0].Status != want {
		t.Fatalf("graph status %q, want %q", online[0].Status, want)
	}
}
