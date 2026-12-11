package daemon

import (
	"github.com/niparis/agent-net/internal/protocol"
)

// herdrClients is what herdr says about a herdr window: whether one is
// attached, and whether herdr could say. It is read once for a server in each
// pass, so a pass asks a server one time however many sessions it holds.
type herdrClients struct {
	attached, known bool
}

// herdrHostedMode is the mode of a session whose process sits in a pane of
// agent-net's own herdr: foreground while a herdr window is attached, and
// background while none is. hosted is false for any other session, and the
// harness keeps its own mode for it. The owner's herdr is never asked
// (decision 0154). clients caches the answers of one pass.
func (d *Daemon) herdrHostedMode(pid int, clients map[string]herdrClients) (mode string, hosted bool) {
	if pid <= 0 {
		return "", false
	}
	h, inHerdr := findHerdrPane(pid)
	if !inHerdr || h.socket == "" {
		return "", false
	}
	bin := d.herdrBinary(h.bin)
	if bin == "" || !d.isAgentNetHerdr(bin, h.socket) {
		return "", false
	}
	c, ok := clients[h.socket]
	if !ok {
		c.attached, c.known = d.herdrClientAttached(h.socket)
		clients[h.socket] = c
	}
	return agyModeFor(true, c.attached, c.known, true), true
}

// herdrHostedPluginMode is the mode a plugin session (Pi, OpenCode) shows. The
// plugin says what its program is: Pi in its terminal says foreground, though
// no one may be looking. A background report stays, as nobody can attach to a
// program that runs without a terminal. A worker is background already.
func (d *Daemon) herdrHostedPluginMode(pid int, reported string) string {
	if reported == protocol.ModeBackground {
		return reported
	}
	if mode, hosted := d.herdrHostedMode(pid, map[string]herdrClients{}); hosted {
		return mode
	}
	return reported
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
