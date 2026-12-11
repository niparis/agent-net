package daemon

import (
	"path/filepath"
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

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
	clients := map[string]herdrClients{}
	for _, pid := range processList() {
		id, ok := codexWindowThread(processArgs(pid))
		if !ok {
			continue
		}
		t, known := threads[id]
		if !known || t.Mode != protocol.ModeUnknown {
			continue
		}
		if mode, hosted := d.herdrHostedMode(pid, clients); hosted {
			t.Mode = mode
			threads[id] = t
		}
	}
}
