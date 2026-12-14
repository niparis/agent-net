package tui

import (
	"context"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/niparis/agent-net/internal/operator"
	"github.com/niparis/agent-net/internal/protocol"
)

// The CTO is a session like any other. The screens only need its name, and
// c or Enter on its row enters it through the same session_enter request.

// ctoNameEvery is how often the screen asks the daemon for the CTO's name. No
// topic carries a rename, so the name is read on this fallback. A rename is
// rare, and R reads it at once.
const ctoNameEvery = 5 * time.Minute

// ctoNameSource is the source that can say the CTO's name.
type ctoNameSource interface {
	CTOSettings(context.Context) (protocol.CTOSettings, error)
}

// ctoNameMsg is the answer to a read of the CTO's name.
type ctoNameMsg struct {
	title string
	err   error
}

// ctoTitle is the name on the owner's screens. Agents never see it.
func (m Model) ctoTitle() string {
	return sanitize(protocol.CTOTitleOrDefault(m.ctoName))
}

// ctoNameTick returns the read of the CTO's name when the last answer is older
// than ctoNameEvery. A read still in flight is not asked again.
func (m *Model) ctoNameTick() tea.Cmd {
	src, ok := m.src.(ctoNameSource)
	if !ok || m.ctoNameReading || m.now().Sub(m.ctoNameAt) < ctoNameEvery {
		return nil
	}
	m.ctoNameReading = true
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), operator.Timeout)
		defer cancel()
		settings, err := src.CTOSettings(ctx)
		return ctoNameMsg{title: settings.Title, err: err}
	}
}

// ctoSessionID is the network session of the CTO. Before the snapshot lists it
// the fixed name is used, and the daemon resolves it.
func (m Model) ctoSessionID() string {
	for _, a := range m.snap.Agents {
		if a.Harness == "cto" {
			return a.SessionID
		}
	}
	return protocol.CTONodeName
}

// openCTO enters the CTO session with the request Enter on its row sends. A
// cold start can start the CTO first, so it gets the longer deadline.
func (m Model) openCTO(id string) (Model, tea.Cmd) {
	return m, m.enterCmdWithin(id, m.ctoTitle(), operator.StartTimeout)
}
