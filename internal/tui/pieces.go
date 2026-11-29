package tui

import (
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"image/color"
	"strings"
)

func statusLabel(status string) string {
	if strings.HasPrefix(strings.TrimSpace(status), "stalled ") {
		return lipgloss.NewStyle().Foreground(roleBase).Background(roleWarning).Render(status)
	}
	switch strings.TrimSpace(status) {
	case "busy":
		return lipgloss.NewStyle().Foreground(roleBase).Background(roleGood).Render(status)
	case "needs you":
		return lipgloss.NewStyle().Foreground(roleBase).Background(roleWarning).Render(status)
	default:
		return sDim.Render(status)
	}
}

func panel(title string, body []string, width int, color color.Color) []string {
	return panelWithBorder(title, body, width, color, roleFaint)
}

func panelWithBorder(title string, body []string, width int, color, borderColor color.Color) []string {
	width = max(width, 4)
	border := lipgloss.NewStyle().Foreground(borderColor)
	heading := lipgloss.NewStyle().Foreground(color).Bold(true).Render(clip(title, width-4))
	top := border.Render("╭─") + heading + border.Render(strings.Repeat("─", max(width-3-ansi.StringWidth(heading), 0))+"╮")
	out := []string{top}
	for _, line := range body {
		out = append(out, border.Render("│")+" "+padStyled(clip(line, width-4), width-4)+" "+border.Render("│"))
	}
	return append(out, border.Render("╰"+strings.Repeat("─", width-2)+"╯"))
}

func panelWithRightHeader(title, right string, body []string, width int, color color.Color) []string {
	out := panel(title, body, width, color)
	border := lipgloss.NewStyle().Foreground(roleFaint)
	heading := lipgloss.NewStyle().Foreground(color).Bold(true).Render(clip(title, width-4))
	right = clip(right, max(width-ansi.StringWidth(heading)-6, 0))
	rule := strings.Repeat("─", max(width-4-ansi.StringWidth(heading)-ansi.StringWidth(right), 0))
	out[0] = border.Render("╭─") + heading + border.Render(rule) + sDim.Render(right) + border.Render("─╮")
	return out
}

func keyHints(parts ...string) string {
	var out []string
	for i := 0; i+1 < len(parts); i += 2 {
		out = append(out, lipgloss.NewStyle().Foreground(roleAccent).Render(parts[i])+" "+sDim.Render(parts[i+1]))
	}
	return strings.Join(out, "  ")
}

func progressBar(frac float64, n int, color color.Color) string {
	n = max(n, 0)
	filled := min(max(int(float64(frac*float64(n))+0.5), 0), n)
	if frac > 0 && n > 0 && filled == 0 {
		filled = 1
	}
	return lipgloss.NewStyle().Foreground(color).Render(strings.Repeat("█", filled)) + lipgloss.NewStyle().Foreground(roleFaint).Render(strings.Repeat("░", n-filled))
}

// selectedRow restores the background after each embedded style reset.
func selectedRow(line string) string {
	sample := lipgloss.NewStyle().Background(roleSelection).Render("x")
	i := strings.Index(sample, "x")
	if i <= 0 {
		return line
	}
	prefix := sample[:i]
	line = strings.ReplaceAll(line, "\x1b[0m", "\x1b[0m"+prefix)
	line = strings.ReplaceAll(line, "\x1b[m", "\x1b[m"+prefix)
	return prefix + line + "\x1b[0m"
}
