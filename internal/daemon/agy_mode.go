package daemon

import (
	"github.com/niparis/agent-net/internal/protocol"
)

// agyHerdrClients is what herdr says about a herdr window: whether one is
// attached, and whether herdr could say. It is read once for a server in each
// discovery pass.
type agyHerdrClients struct {
	attached, known bool
}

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
func (d *Daemon) agySessionMode(pid int, clients map[string]agyHerdrClients) string {
	if pid <= 0 {
		return protocol.ModeUnknown
	}
	h, inHerdr := findHerdrPane(pid)
	if !inHerdr {
		return agyModeFor(false, false, false, processHasTerminal(pid))
	}
	// A herdr pane gives its process a terminal, so any pane outside
	// agent-net's own herdr is foreground.
	if h.socket == "" {
		return agyModeFor(false, false, false, true)
	}
	bin := d.herdrBinary(h.bin)
	if bin == "" {
		return agyModeFor(false, false, false, true)
	}
	if !d.isAgentNetHerdr(bin, h.socket) {
		// The owner's herdr is read-only (decision 0154).
		return agyModeFor(false, false, false, true)
	}
	c, ok := clients[h.socket]
	if !ok {
		c.attached, c.known = d.herdrClientAttached(h.socket)
		clients[h.socket] = c
	}
	return agyModeFor(true, c.attached, c.known, true)
}

// herdrClientAttached asks herdr whether a window is attached. herdr exposes
// this only through the answer to client.window_title.clear: a title agent-net
// never set is cleared, and the answer says whether a foreground client was
// there to take it.
func (d *Daemon) herdrClientAttached(socket string) (attached, known bool) {
	if d.cfg.testHerdrClientAttached != nil {
		return d.cfg.testHerdrClientAttached(socket)
	}
	var title struct {
		Reason string `json:"reason"`
	}
	if err := herdrAPI(socket, "client.window_title.clear", struct{}{}, &title); err != nil {
		return false, false
	}
	return title.Reason != "no_foreground_client", true
}

// setAgyModes fills Mode for the discovered agy sessions.
func (d *Daemon) setAgyModes(infos []protocol.SessionInfo) {
	clients := map[string]agyHerdrClients{}
	for i := range infos {
		infos[i].Mode = d.agySessionMode(infos[i].PID, clients)
	}
}
