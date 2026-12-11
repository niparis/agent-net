package daemon

import (
	"github.com/niparis/agent-net/internal/protocol"
)

// agyModeFor says how an agy session runs. A session agent-net hosts in its
// own herdr is foreground while a herdr window is attached and background
// while none is. Any other session is foreground when it has a terminal, and
// unknown when it has none. It is never blank.
func agyModeFor(hosted, attached, known, terminal bool) string {
	if hosted {
		switch {
		case !known:
			return protocol.ModeUnknown
		case attached:
			return protocol.ModeForeground
		default:
			return protocol.ModeBackground
		}
	}
	if terminal {
		return protocol.ModeForeground
	}
	return protocol.ModeUnknown
}

// agySessionMode reads the mode of one discovered agy session. clients caches
// the herdr answers of one discovery pass, so a server is asked once.
func (d *Daemon) agySessionMode(pid int, clients map[string]herdrClients) string {
	if pid <= 0 {
		return protocol.ModeUnknown
	}
	if mode, hosted := d.herdrHostedMode(pid, clients); hosted {
		return mode
	}
	if _, inHerdr := findHerdrPane(pid); inHerdr {
		// A herdr pane gives its process a terminal, so any pane outside
		// agent-net's own herdr is foreground.
		return agyModeFor(false, false, false, true)
	}
	return agyModeFor(false, false, false, processHasTerminal(pid))
}

// setAgyModes fills Mode for the discovered agy sessions.
func (d *Daemon) setAgyModes(infos []protocol.SessionInfo) {
	clients := map[string]herdrClients{}
	for i := range infos {
		infos[i].Mode = d.agySessionMode(infos[i].PID, clients)
	}
}
