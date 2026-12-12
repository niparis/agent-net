package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/niparis/agent-net/internal/protocol"
)

// A lasting Claude background session that went offline without agent-net
// stopping it says so in the Messages feed, with the reason the daemon saw.
// Frames at 80x24 and 120x34 go to AGENT_NET_PROOF_DIR when it is set
// (scripts/session-lost-proof.sh).
func TestSessionLostFeedProofScenario(t *testing.T) {
	const reason = "process gone, session file present, job done, background service running, Claude Code 2.1.346"
	snap := fakeSnapshot()
	// s_2 is the background Claude session in a worktree.
	for i := range snap.Agents {
		if snap.Agents[i].SessionID == "s_0000000000000002" {
			snap.Agents[i].Online, snap.Agents[i].Status = false, "unknown"
		}
	}
	events := append(fakeEvents(), protocol.FeedEvent{Event: protocol.Event{
		ID: 13, Time: t0, Kind: "session.lost", SessionID: "s_0000000000000002", Hostname: "Mac",
		Detail: `reason="` + reason + `"`,
	}})
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		src := &fakeSource{snap: snap, events: events}
		m := New(src)
		m.loc, m.now = time.UTC, func() time.Time { return t0 }
		m = send(m, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		m = refresh(m, src)
		m = keys(m, "4", "tab", "tab")
		m = drainSnippets(t, m)
		frame := ansi.Strip(m.testView())
		if !strings.Contains(frame, "strategies went offline: process gone") {
			t.Fatalf("%dx%d: the feed does not say why the session went offline:\n%s", size[0], size[1], frame)
		}
		writeProofFrame(t, "session-lost", size[0], size[1], "open",
			"open Messages, then the System sub-tab, after a lasting Claude background session left discovery",
			"the session line says it went offline and gives the reason the daemon saw", frame)
	}
}
