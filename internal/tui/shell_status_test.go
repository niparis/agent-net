package tui

import (
	"fmt"
	"strings"
	"testing"
)

// The short STATUS cell says "bg task" for a session with a background task.
// The word "shell" alone reads like an exited session, so the TUI never shows it.
func TestShellStatusIsNotShownAsShell(t *testing.T) {
	if got := statusShort("shell"); got != "bg task" {
		t.Fatalf("statusShort(shell) = %q, want bg task", got)
	}
	if got := statusShort("exited"); got != "exited" {
		t.Fatalf("statusShort(exited) = %q, want exited", got)
	}
}

// The detail pane title says in full what the session is doing.
func TestShellDetailTitleNamesBackgroundTask(t *testing.T) {
	m := newModel(120, 34)
	a := m.snap.Agents[0]
	a.Online, a.Status = true, "shell"
	title, _ := m.detailLeft(a, 80, 20)
	if !strings.Contains(title, "idle, background task") {
		t.Fatalf("detail title %q does not name the background task", title)
	}
	if strings.Contains(title, "shell") {
		t.Fatalf("detail title %q still says shell", title)
	}
	a.Status = "exited"
	title, _ = m.detailLeft(a, 80, 20)
	if strings.Contains(title, "background task") || !strings.Contains(title, "exited") {
		t.Fatalf("exited detail title %q", title)
	}
}

// A session with a background task, selected, with its details open, at both
// sizes the owner uses.
func TestShellSessionDetailGolden(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		m := quietFixtures(newModel(size[0], size[1]))
		m = keys(selectID(m, "s_0000000000000005"), "d")
		golden(t, fmt.Sprintf("shell_detail_%dx%d", size[0], size[1]), m.testView())
	}
}
