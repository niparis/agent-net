package daemon

import (
	"path/filepath"
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

// herdrClients is what herdr says about a herdr window: whether one is
// attached, and whether herdr could say. It is read once for a server in each
// pass, so a pass asks a server one time however many sessions it holds.
type herdrClients struct {
	attached, known bool
}

// herdrModeProbe shares client answers across one session discovery pass.
type herdrModeProbe struct {
	d       *Daemon
	clients map[string]herdrClients
}

// hosted is the mode of a session whose process sits in a pane of
// agent-net's own herdr: foreground while a herdr window is attached, and
// background while none is. hosted is false for any other session, and the
// harness keeps its own mode for it. The owner's herdr is never asked
// (decision 0154). clients caches the answers of one pass.
func (p *herdrModeProbe) hosted(pid int) (mode string, hosted, inHerdr bool) {
	if pid <= 0 {
		return "", false, false
	}
	h, inHerdr := findHerdrPane(pid)
	if !inHerdr || h.socket == "" {
		return "", false, inHerdr
	}
	bin := p.d.herdrBinary(h.bin)
	if bin == "" || !p.d.isAgentNetHerdr(bin, h.socket) {
		return "", false, true
	}
	c, ok := p.clients[h.socket]
	if !ok {
		c.attached, c.known = p.d.herdrClientAttached(h.socket)
		p.clients[h.socket] = c
	}
	return agyModeFor(true, c.attached, c.known, true), true, true
}

// herdrHostedPluginMode is the mode a plugin session (Pi, OpenCode) shows. The
// plugin says what its program is: Pi in its terminal says foreground, though
// no one may be looking. A background report stays, as nobody can attach to a
// program that runs without a terminal. A worker is background already.
func (d *Daemon) herdrHostedPluginMode(pid int, reported string) string {
	if reported == protocol.ModeBackground {
		return reported
	}
	probe := herdrModeProbe{d: d, clients: map[string]herdrClients{}}
	if mode, hosted, _ := probe.hosted(pid); hosted {
		return mode
	}
	return reported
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

func (p *herdrModeProbe) agy(pid int) string {
	if pid <= 0 {
		return protocol.ModeUnknown
	}
	mode, hosted, inHerdr := p.hosted(pid)
	if hosted {
		return mode
	}
	if inHerdr {
		// A herdr pane gives its process a terminal, including the owner's herdr.
		return agyModeFor(false, false, false, true)
	}
	return agyModeFor(false, false, false, processHasTerminal(pid))
}

// setAgyModes fills Mode for the discovered agy sessions.
func (d *Daemon) setAgyModes(infos []protocol.SessionInfo) {
	probe := herdrModeProbe{d: d, clients: map[string]herdrClients{}}
	for i := range infos {
		infos[i].Mode = probe.agy(infos[i].PID)
	}
}

// codexWindowThread is the thread a `codex resume --remote unix:// <thread>`
// window shows. That is the window Enter opens (enter.go), and it is the only
// process that tells where a thread of the shared app server is looked at.
func codexWindowThread(args []string) (string, bool) {
	if len(args) < 4 || !strings.HasPrefix(filepath.Base(args[0]), "codex") {
		return "", false
	}
	resume, remote := false, false
	for _, a := range args[1:] {
		switch {
		case a == "resume":
			resume = true
		case a == "--remote":
			remote = true
		}
	}
	if !resume || !remote {
		return "", false
	}
	return args[len(args)-1], true
}

// setCodexHerdrModes gives a lasting Codex thread the herdr window mode when
// its window runs in agent-net's own herdr. Codex cannot say whether anyone
// looks at a thread, so the thread keeps "unknown" otherwise. It runs inside
// the thread pass that already runs, and reads the process list only when a
// thread has no mode yet. It holds no lock.
func (d *Daemon) setCodexHerdrModes(threads map[string]codexThread) {
	open := false
	for _, t := range threads {
		if t.Mode == protocol.ModeUnknown {
			open = true
			break
		}
	}
	if !open {
		return
	}
	probe := herdrModeProbe{d: d, clients: map[string]herdrClients{}}
	for _, pid := range processList() {
		id, ok := codexWindowThread(processArgs(pid))
		if !ok {
			continue
		}
		t, known := threads[id]
		if !known || t.Mode != protocol.ModeUnknown {
			continue
		}
		if mode, hosted, _ := probe.hosted(pid); hosted {
			t.Mode = mode
			threads[id] = t
		}
	}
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
