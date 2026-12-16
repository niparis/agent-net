package tui

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// The owner's own session is never hidden: hiding it would remove the only
// way back into the TUI's owner chat.
func TestOwnerSessionCannotBeHidden(t *testing.T) {
	src := &fakeSource{snap: fakeSnapshot(), events: fakeEvents()}
	m := hiddenModel(120, 34, src)
	m.snap.Agents = append(m.snap.Agents, protocol.AgentView{SessionID: "s_owner", Harness: protocol.OwnerHarness, Online: true})
	m.selected = "s_owner"
	if _, cmd := m.toggleHiddenSession(); cmd != nil {
		t.Fatal("the owner session started a hidden-items update")
	}
	// A normal session does.
	m.selected = "s_0000000000000003"
	if _, cmd := m.toggleHiddenSession(); cmd == nil {
		t.Fatal("a normal session did not start a hidden-items update")
	}
}
