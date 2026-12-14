package tui

import (
	"strings"
	"testing"
)

// A session two agy processes hold says so in its row and its detail, so the
// owner can close one.
func TestSessionTwoAgyProcessesScene(t *testing.T) {
	const warning = "2 agy processes hold this conversation (pid 20141 and 73459). Messages go to pid 73459. Close the other one."
	for _, size := range []struct{ w, h int }{{80, 24}, {120, 34}} {
		m := quietFixtures(newModel(size.w, size.h))
		m.activeOnly = false
		a := &m.snap.Agents[0]
		a.Harness, a.Status, a.Warning = "agy", "idle", warning
		m.selected = a.SessionID
		list := m.testView()
		if !strings.Contains(list, "2 agy proc") {
			t.Fatalf("%dx%d: the row does not say it:\n%s", size.w, size.h, list)
		}
		golden(t, "sessions_two_agy_"+itoa(size.w)+"x"+itoa(size.h), list)
		m.expand = true
		m = settle(m) // the detail pane reads the session's processes
		detail := m.testView()
		if !strings.Contains(detail, "other one.") {
			t.Fatalf("%dx%d: the detail does not show the whole warning:\n%s", size.w, size.h, detail)
		}
		golden(t, "sessions_two_agy_detail_"+itoa(size.w)+"x"+itoa(size.h), detail)
	}
}
