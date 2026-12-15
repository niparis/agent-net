package tui

// mapView draws the selected agent card in the network's content area.
func (m Model) mapView(w, h int) []string { return m.mapFocusView(w, h) }
