package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// An agy session has no compaction command, and the TASK cell still shows the
// task it announced: that line is the one the owner reads for each session.
func TestAgyRowShowsAnnouncedTask(t *testing.T) {
	const task = "more: standing by to spot-check Standing Orders Slice 2"
	for _, size := range []struct{ w, h int }{{80, 24}, {120, 34}} {
		m := quietFixtures(newModel(size.w, size.h))
		m.activeOnly = false
		a := &m.snap.Agents[0]
		a.Harness, a.Model, a.Worker = "agy", "gemini-3.8-flash-low", nil
		a.Status, a.Online = "idle", true
		a.Profile.Task = task
		m.selected = a.SessionID
		view := m.testView()
		if strings.Contains(view, "compaction not supp") {
			t.Fatalf("%dx%d: the TASK cell still shows the compaction note:\n%s", size.w, size.h, view)
		}
		if !strings.Contains(view, "more: stand") {
			t.Fatalf("%dx%d: the announced task is missing:\n%s", size.w, size.h, view)
		}
		golden(t, "sessions_agy_task_"+itoa(size.w)+"x"+itoa(size.h), view)
	}
}

func TestIdleCompactionRowNote(t *testing.T) {
	m := Model{loc: time.UTC}
	for _, tc := range []struct{ reason, want string }{
		{"fill 82%", "compacted 22:13 (fill 82%)"},
		{"idle", "compacted 22:13 (idle)"},
		{"", "compacted 22:13 (idle)"},
	} {
		a := protocol.AgentView{LastCompactedAt: 1700000000, LastCompactedReason: tc.reason, Status: "idle"}
		if got := m.sessionTaskText(a); got != tc.want {
			t.Fatalf("reason %q note=%q, want %q", tc.reason, got, tc.want)
		}
	}
}
