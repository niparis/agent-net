package tui

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestClaudeDeliveryWarningViews(t *testing.T) {
	const warning = "Claude delivery broken by Claude Code test"
	h := []protocol.HarnessInfo{{Name: "claude", DeliveryWarning: warning}}
	m := Model{}
	row := machineRow{nodeID: "machine", harnesses: h}
	if got := m.machineHarnessNote(row, []machineRow{row}); got != warning {
		t.Fatal(got)
	}
}
