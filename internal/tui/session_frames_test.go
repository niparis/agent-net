package tui

import (
	"path/filepath"
	"testing"
)

// The New session form as the owner sees it before he presses Enter. It is
// opened from Sessions, and the typed folder is new, not a git repository, or
// outside home. The frames show which hints show before the daemon answers the
// start.

// frameForm opens the New session form with a home folder the test controls.
func frameForm(t *testing.T, w, h int) (Model, string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "claude-config"))
	m, _ := workerModel(w, h)
	m = selectID(m, "s_0000000000000002")
	m.home = home
	m, _ = press(m, sessionKey())
	return m, home
}

func TestNewSessionFormFramesBeforeEnter(t *testing.T) {
	cases := []struct {
		name, value string
		plainFolder bool
	}{
		{"new_folder", "~/code/garden-planner", false},
		{"not_git", "~/code/notes", true},
		{"outside_home", "/etc/agent-net-garden", false},
	}
	for _, size := range []struct{ w, h int }{{80, 24}, {120, 34}} {
		for _, tc := range cases {
			name := "view_" + itoa(size.w) + "x" + itoa(size.h) + "_new_session_frame_sessions_" + tc.name
			t.Run(name, func(t *testing.T) {
				m, home := frameForm(t, size.w, size.h)
				if tc.plainFolder {
					plainFolder(t, home, "code/notes")
				}
				m.sform.in[sProject].SetValue("")
				m = focusSessionField(m, sProject)
				m = typeText(m, tc.value)
				m.sform.in[sHarness].SetValue("pi")
				golden(t, name, m.testView())
			})
		}
	}
}
