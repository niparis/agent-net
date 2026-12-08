package tui

import (
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// noticeLine is the result of the last action, on the key line where the hints
// sit. It is one row, so showing or clearing it never moves the layout:
// "!" and the error colour when it failed, the accent colour otherwise. The
// bool is false when there is no result to show.
func (m Model) noticeLine(w int) (string, bool) {
	n := m.activeNotice()
	if n == nil {
		return "", false
	}
	prefix := "  "
	if a := m.sessionPending; a != nil {
		var line string
		switch a.kind {
		case askRaiseMax:
			line = confirmLineWithHint(sanitize(a.display), "y raise the max to "+string(a.change.Value)+" and start · esc cancel", w)
		case askCreateFolder:
			line = confirmName("Create ", sanitize(a.display), " on "+sanitize(a.host)+" and run git init?", w)
		case askTrustClaude:
			line = confirmName("Trust ", sanitize(a.display), " for Claude Code?", w)
		}
		return m.noticeStyle(n).Render(line), true
	}
	if a := m.moveConfirm; a != nil {
		suffix := moveQuestion + confirmSuffix
		name := sanitize(a.Profile.Name)
		return m.noticeStyle(n).Render("Move " + clip(name, max(w-len("Move ")-len(suffix), 0)) + suffix), true
	}
	if a := m.resumeConfirm; a != nil {
		suffix := m.resumeQuestion(*a)
		name := sanitize(a.Profile.Name)
		return m.noticeStyle(n).Render("Resume " + clip(name, max(w-len("Resume ")-len(suffix), 0)) + suffix), true
	}
	if n.err {
		prefix = "! "
	}
	return m.noticeStyle(n).Render(clipNotice(prefix+sanitize(n.text), w)), true
}

// clipNotice cuts a result line to the screen. A line about a gone folder
// loses the front of the path, not its end: the end is what names the folder.
func clipNotice(line string, w int) string {
	const gone = "folder is gone: "
	head, path, ok := strings.Cut(line, gone)
	if !ok || ansi.StringWidth(line) <= w {
		return clip(line, w)
	}
	head += gone + "…"
	for ansi.StringWidth(head+path) > w {
		i := strings.IndexByte(path[min(1, len(path)):], '/')
		if i < 0 {
			break
		}
		path = path[i+1:]
	}
	return clip(head+path, w)
}

// noticeStyle is the colour of the result: full brightness for the hold, then
// three steps toward dim while it fades.
func (m Model) noticeStyle(n *notice) lipgloss.Style {
	base := roleAccent
	if n.err {
		base = roleError
	}
	age := m.now().Sub(n.at)
	if age < n.hold() {
		return lipgloss.NewStyle().Foreground(base)
	}
	elapsed := age - n.hold()
	step := int((elapsed + noticeFadeStep - 1) / noticeFadeStep)
	if step > 3 {
		step = 3
	}
	return lipgloss.NewStyle().Foreground(blendColor(base, roleDim, float64(step)/3))
}
