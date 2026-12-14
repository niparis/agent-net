package tui

import (
	"charm.land/lipgloss/v2"
)

// mapView draws the selected agent card in the network's content area.
func (m Model) mapView(w, h int) []string { return m.mapFocusView(w, h) }

func mapLevelStyle(level string) lipgloss.Style {
	switch level {
	case "mature":
		return lipgloss.NewStyle().Foreground(roleMature)
	case "critical":
		return sBad
	case "growing":
		return sBusy
	case "early":
		return sNeeds
	}
	return sDim
}
