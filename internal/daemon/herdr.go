package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// Entering a session that runs in herdr (decision 0002, W16; herdr is a
// terminal multiplexer for coding agents).
//
// herdr is client/server. The panes live in the server, and the owner's
// terminal is a client. Every process in a pane has HERDR_ENV=1, HERDR_PANE_ID
// and HERDR_SOCKET_PATH (the server) in its environment. When macOS does not
// expose those variables, the daemon can identify a herdr server in the
// process ancestry and probe its socket. The normal path focuses that pane,
// although an already attached client may stay on its previous tab. The
// direct attach command remains the fallback for clients without Herdr.
//
// Two direct attaches cannot share a terminal. Without --takeover the second
// one fails with a clear error and the first stays. With --takeover the first
// one is thrown out. The owner's normal herdr client is not a direct attach,
// so it is not touched either way. Enter takes over: a client left behind by
// an earlier Enter, or by a window the owner closed, must not block the view
// he asks for now. The newest Enter wins, like re-attaching a multiplexer.
// (Decision 0167 keeps this to herdr-hosted terminals, not Claude or OpenCode
// attaches of their own.)

// herdrPane is where a session's process runs in herdr.
type herdrPane struct {
	id, socket, bin, session string
}

var herdrIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:_.-]{0,63}$`)
var herdrSessionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

// findHerdrPane reads the herdr variables of pid, or of the closest parent that
// has them (a launcher may have cleaned the environment of the child).
func findHerdrPane(pid int) (herdrPane, bool) {
	for p, depth := pid, 0; p > 1 && depth < 64; depth++ {
		var h herdrPane
		isHerdr := false
		for _, kv := range processEnviron(p) {
			k, v, _ := strings.Cut(kv, "=")
			switch k {
			case "HERDR_ENV":
				isHerdr = v == "1"
			case "HERDR_PANE_ID":
				h.id = v
			case "HERDR_SOCKET_PATH":
				h.socket = v
			case "HERDR_BIN_PATH":
				h.bin = v
			}
		}
		if isHerdr && herdrIDRe.MatchString(h.id) {
			if h.socket != "" && !filepath.IsAbs(h.socket) {
				h.socket = ""
			}
			return h, true
		}
		parent, err := processParentPID(p)
		if err != nil {
			break
		}
		p = parent
	}
	return herdrPane{}, false
}

// findHerdrServer finds a Herdr server in pid's parent chain when the process
// environments do not expose Herdr's pane variables.
func findHerdrServer(pid int) (herdrPane, bool) {
	h, _, ok := findHerdrServerProcess(pid)
	return h, ok
}

// findHerdrServerProcess finds the herdr server above pid and its own pid. A
// live server with a missing socket file is still found this way.
func findHerdrServerProcess(pid int) (herdrPane, int, bool) {
	for p, depth := pid, 0; p > 1 && depth < 64; depth++ {
		if h, ok := herdrServerArgs(processArgs(p)); ok {
			return h, p, true
		}
		parent, err := processParentPID(p)
		if err != nil {
			break
		}
		p = parent
	}
	return herdrPane{}, 0, false
}

func herdrServerArgs(args []string) (herdrPane, bool) {
	if len(args) < 2 || filepath.Base(args[0]) != "herdr" {
		return herdrPane{}, false
	}
	h := herdrPane{bin: args[0]}
	server := false
	for i := 1; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "server":
			server = true
		case strings.HasPrefix(a, "--socket="):
			h.socket = strings.TrimPrefix(a, "--socket=")
		case strings.HasPrefix(a, "--socket-path="):
			h.socket = strings.TrimPrefix(a, "--socket-path=")
		case (a == "--socket" || a == "--socket-path" || a == "-S") && i+1 < len(args):
			i++
			h.socket = args[i]
		case a == "--session" && i+1 < len(args):
			i++
			h.session = args[i]
		case strings.HasPrefix(a, "--session="):
			h.session = strings.TrimPrefix(a, "--session=")
		}
	}
	if !server {
		return herdrPane{}, false
	}
	if h.socket != "" && !filepath.IsAbs(h.socket) {
		h.socket = ""
	}
	if !herdrSessionRe.MatchString(h.session) {
		h.session = ""
	}
	return h, true
}

// herdrSocketCandidates returns explicit server sockets first, then Herdr's
// documented config socket and common per-user config locations. A candidate
// is accepted only after the server answers the pane-list API.
func herdrSocketCandidates(h herdrPane) []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if filepath.IsAbs(p) && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	add(h.socket)

	var configDirs []string
	if xdg := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(xdg) {
		configDirs = append(configDirs, xdg)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		configDirs = append(configDirs,
			filepath.Join(home, ".config"),
			filepath.Join(home, "Library", "Application Support"),
		)
	}
	for _, dir := range configDirs {
		if h.session != "" {
			add(filepath.Join(dir, "herdr", "sessions", h.session, "herdr.sock"))
		}
		add(filepath.Join(dir, "herdr", "herdr.sock"))
	}
	return out
}

func (d *Daemon) herdrPanesFromServer(bin string, h herdrPane) ([]herdrPaneInfo, string, error) {
	var lastErr error
	for _, socket := range herdrSocketCandidates(h) {
		panes, err := d.herdrPanes(bin, socket)
		if err == nil {
			return panes, socket, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("no herdr socket to ask")
	}
	return nil, "", lastErr
}

// herdrBinary honors an explicit pane hint, then uses the harness search.
func (d *Daemon) herdrBinary(hint string) string {
	if filepath.IsAbs(hint) && isExecutable(hint) && herdrAllowed(d, hint) {
		return hint
	}
	bin, _ := d.lookupHerdrBinary()
	return bin
}

// paneHerdr is the herdr that drives the server of h: the one the pane names.
// agent-net's own server can have moved to a newer herdr since the pane's
// program started (herdr_update.go), so there the newer of the two is used.
func (d *Daemon) paneHerdr(h herdrPane) string {
	bin := d.herdrBinary(h.bin)
	if h.session != agentNetHerdrSession && filepath.Base(filepath.Dir(h.socket)) != agentNetHerdrSession {
		return bin
	}
	// A herdr that gives no version cannot be compared: look for no other.
	have := d.herdrVersion(bin)
	if have == "" {
		return bin
	}
	if found := d.herdrBinary(""); found != bin && herdrOlder(have, d.herdrVersion(found)) {
		return found
	}
	return bin
}

func isExecutable(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0
}

// herdrError is an error herdr's CLI reports as JSON. Its message alone is
// shown: the owner's status line has no room for the envelope.
type herdrError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *herdrError) Error() string { return e.Message }

// herdrServerIsOlder says the running server refuses this herdr because the
// server is from an older one, as after an upgrade. A server that is newer is
// left alone: moving it would put it back a version.
func herdrServerIsOlder(err error) bool {
	var e *herdrError
	return errors.As(err, &e) && e.Code == "protocol_mismatch" && strings.Contains(e.Message, "is newer than server")
}

// herdrRun runs a herdr command against one server and returns its output.
// A failure keeps herdr's own message, which is what the owner needs to read in
// an Enter note, instead of only the exit status.
func (d *Daemon) herdrRun(bin, socket string, args ...string) ([]byte, error) {
	if !herdrAllowed(d, bin) {
		return nil, fmt.Errorf("herdr at %s is not allowed here", bin)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	env := herdrCleanEnv()
	if socket != "" {
		env = append(env, "HERDR_SOCKET_PATH="+socket)
	}
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		d.invalidateBinary("herdr", bin)
		if text := strings.TrimSpace(stderr.String()); text != "" {
			var r struct {
				Error herdrError `json:"error"`
			}
			if json.Unmarshal([]byte(text), &r) == nil && r.Error.Message != "" {
				return out, &r.Error
			}
			return out, fmt.Errorf("%w: %s", err, text)
		}
	}
	return out, err
}

type herdrPaneInfo struct {
	PaneID     string `json:"pane_id"`
	TabID      string `json:"tab_id"`
	TerminalID string `json:"terminal_id"`
	Agent      string `json:"agent"`
	Focused    bool   `json:"focused"`
	Session    *struct {
		Agent string `json:"agent"`
		Kind  string `json:"kind"`
		Value string `json:"value"`
	} `json:"agent_session"`
}

// herdrVisibleScreen reads the visible screen of one pane as ANSI, so a caller
// can tell the owner's typed text from the dim hints a program draws. It reads
// only, so it is safe on the owner's herdr too (decision 0154).
func (d *Daemon) herdrVisibleScreen(bin, socket, pane string) (string, error) {
	out, err := d.herdrRun(bin, socket, "pane", "read", pane, "--source", "visible", "--format", "ansi")
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// herdrPanes lists the panes of a server.
func (d *Daemon) herdrPanes(bin, socket string) ([]herdrPaneInfo, error) {
	out, err := d.herdrRun(bin, socket, "pane", "list")
	if err != nil {
		return nil, err
	}
	var r struct {
		Result struct {
			Panes *[]herdrPaneInfo `json:"panes"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return nil, err
	}
	if r.Result.Panes == nil {
		return nil, fmt.Errorf("herdr pane list response has no panes")
	}
	return *r.Result.Panes, nil
}

// herdrProcessInfo is a pane's shell and the processes of its terminal's
// foreground group.
type herdrProcessInfo struct {
	ShellPID int `json:"shell_pid"`
	Procs    []struct {
		PID  int      `json:"pid"`
		Argv []string `json:"argv"`
	} `json:"foreground_processes"`
}

func (d *Daemon) herdrProcessInfo(bin, socket, pane string) (herdrProcessInfo, error) {
	var r struct {
		Result struct {
			Info herdrProcessInfo `json:"process_info"`
		} `json:"result"`
	}
	out, err := d.herdrRun(bin, socket, "pane", "process-info", "--pane", pane)
	if err == nil {
		err = json.Unmarshal(out, &r)
	}
	return r.Result.Info, err
}

// herdrForeground says whether pid may read the pane's terminal now. It is
// false only when herdr lists the foreground processes and pid is not one of
// them, and others then names them. A failed call or an empty list tells
// nothing: herdr on every platform has not been checked, and holding text on a
// guess would stall idle sessions.
func (d *Daemon) herdrForeground(bin, socket, pane string, pid int) (others string, ok bool) {
	info, err := d.herdrProcessInfo(bin, socket, pane)
	if err != nil || len(info.Procs) == 0 {
		return "", true
	}
	var names []string
	for _, p := range info.Procs {
		if p.PID == pid {
			return "", true
		}
		name := strconv.Itoa(p.PID)
		if len(p.Argv) > 0 {
			name += " " + strconv.Quote(p.Argv[0])
		}
		names = append(names, name)
	}
	return strings.Join(names, ", "), false
}

// herdrHolds says whether the pane runs one of the pids (its shell, or a
// process of its foreground group).
func (d *Daemon) herdrHolds(bin, socket, pane string, pids map[int]bool) bool {
	for _, p := range d.herdrPaneProcesses(bin, socket, pane) {
		if pids[p] {
			return true
		}
	}
	return false
}

// herdrPaneProcesses lists the pids of a pane: its shell and the processes of
// its foreground group.
func (d *Daemon) herdrPaneProcesses(bin, socket, pane string) []int {
	info, err := d.herdrProcessInfo(bin, socket, pane)
	if err != nil {
		return nil
	}
	var pids []int
	if info.ShellPID > 1 {
		pids = append(pids, info.ShellPID)
	}
	for _, p := range info.Procs {
		if p.PID > 1 {
			pids = append(pids, p.PID)
		}
	}
	return pids
}

// pidChain is pid and its parents.
func pidChain(pid int) map[int]bool {
	chain := map[int]bool{}
	for p, depth := pid, 0; p > 1 && depth < 64; depth++ {
		chain[p] = true
		parent, err := processParentPID(p)
		if err != nil {
			break
		}
		p = parent
	}
	return chain
}

// herdrPlan finds the herdr pane of a session. ok is false when
// the session does not run in herdr. When ok is
// true the plan is final, with a command or with a note that says why not.
// Pi uses it because it has no attach client: its view is the pane it runs in.
func (d *Daemon) herdrPlan(info protocol.SessionInfo, q protocol.EnterRequest, plan protocol.EnterPlan, name string) (protocol.EnterPlan, bool) {
	h, found := findHerdrPane(info.PID)
	fromServer := false
	if !found {
		h, found = findHerdrServer(info.PID)
		fromServer = found
	}
	if !found {
		return protocol.EnterPlan{}, false
	}
	where := firstNonEmpty(plan.Host, "its machine")
	note := func(format string, a ...any) (protocol.EnterPlan, bool) {
		return protocol.EnterPlan{Host: plan.Host, Name: plan.Name, Note: fmt.Sprintf(format, a...)}, true
	}
	bin := d.paneHerdr(h)
	if bin == "" {
		return note("%s runs in herdr, but herdr is not installed where agent-net can find it: open its window on %s", name, where)
	}
	var panes []herdrPaneInfo
	if fromServer {
		var err error
		panes, h.socket, err = d.herdrPanesFromServer(bin, h)
		if err != nil {
			return d.herdrNoServerNote(plan.Host, name, where, info.PID, h, bin, err), true
		}
	} else {
		var err error
		panes, err = d.herdrPanes(bin, h.socket)
		if err != nil {
			return d.herdrNoServerNote(plan.Host, name, where, info.PID, h, bin, err), true
		}
	}
	// The pane in the environment is the one the process started in. A moved
	// pane gets a new ID, so check that the pane still holds the process, and
	// look at the other panes if it does not.
	pids := pidChain(info.PID)
	var pane *herdrPaneInfo
	for i := range panes {
		if panes[i].PaneID == h.id && d.herdrHolds(bin, h.socket, h.id, pids) {
			pane = &panes[i]
			break
		}
	}
	for i := 0; pane == nil && i < len(panes); i++ {
		if panes[i].PaneID != h.id && d.herdrHolds(bin, h.socket, panes[i].PaneID, pids) {
			pane = &panes[i]
		}
	}
	if pane == nil {
		return note("%s was in herdr pane %s, which has closed, and no other pane of that herdr server holds it: open its window on %s", name, h.id, where)
	}
	argv := []string{"env", "-u", "HERDR_SESSION"}
	if h.socket != "" {
		argv = append(argv, "HERDR_SOCKET_PATH="+h.socket)
	}
	// herdr 0.9 draws the sidebar in the client, so the client of agent-net's
	// own server reads agent-net's config. A pane of the owner's herdr keeps
	// the owner's config.
	if d.isAgentNetHerdr(bin, h.socket) {
		argv = append(argv, d.agentNetClientConfigArg(bin)...)
	}
	// The asking machine has a herdr client: focus the pane, so the client
	// opens on it. The owner's own herdr is read-only (decision 0154), so only
	// a pane of agent-net's server is focused; the note names the pane.
	if q.HerdrClient && d.isAgentNetHerdr(bin, h.socket) {
		var err error
		if pane.Agent != "" {
			_, err = d.herdrRun(bin, h.socket, "agent", "focus", pane.PaneID)
		} else if herdrIDRe.MatchString(pane.TabID) {
			_, err = d.herdrRun(bin, h.socket, "tab", "focus", pane.TabID)
		} else {
			err = fmt.Errorf("pane has no tab ID")
		}
		if err != nil {
			return note("cannot focus %s in herdr; open pane %s on %s", name, pane.PaneID, where)
		}
	}
	switch {
	case pane.Agent != "" && herdrIDRe.MatchString(pane.PaneID):
		argv = append(argv, bin, "agent", "attach", pane.PaneID, "--takeover")
	case herdrIDRe.MatchString(pane.TerminalID): // herdr does not know an agent there: attach the terminal
		argv = append(argv, bin, "terminal", "attach", pane.TerminalID, "--takeover")
	default:
		return note("%s runs in herdr pane %s, which cannot be attached: open its window on %s", name, pane.PaneID, where)
	}
	out := protocol.EnterPlan{
		Argv: argv, Host: plan.Host, Name: plan.Name,
		Note: fmt.Sprintf("Press ctrl+] to come back here; %s keeps running.", name),
	}
	if q.HerdrClient && herdrIDRe.MatchString(pane.PaneID) {
		out.HerdrPane, out.HerdrSession = pane.PaneID, d.herdrSessionOf(bin, h)
	}
	return out, true
}

// herdrNoServerNote is the note for a session whose herdr server does not
// answer. It carries herdr's own error. A herdr server that is alive while its
// socket file is gone cannot be reached again; when it is agent-net's own
// server, agent-net starts a new one so later views work, and the note says to
// restart the session.
func (d *Daemon) herdrNoServerNote(host, name, where string, pid int, h herdrPane, bin string, cause error) protocol.EnterPlan {
	server, serverPID, found := findHerdrServerProcess(pid)
	socket := firstNonEmpty(h.socket, server.socket)
	if socket == "" {
		if candidates := herdrSocketCandidates(server); len(candidates) > 0 {
			socket = candidates[0]
		}
	}
	at := firstNonEmpty(socket, "its socket")
	if found && socket != "" && !fileExists(socket) && d.herdrIsAgentNet(bin, socket, server) {
		_, err := d.agentNetHerdr(bin)
		if err != nil {
			d.herdrLogf("agent-net's herdr server (pid %d) lost its socket %s: %v; starting a new server failed: %v", serverPID, socket, cause, err)
			return protocol.EnterPlan{Host: host, Name: name, Note: fmt.Sprintf("agent-net's herdr server lost its socket (%v), and a new one failed: %v. Open its window on %s.", cause, err, where)}
		}
		d.herdrLogf("agent-net's herdr server (pid %d) lost its socket %s: %v; started a new server", serverPID, socket, cause)
		return protocol.EnterPlan{Host: host, Name: name, Note: fmt.Sprintf("agent-net's herdr server lost its socket (%v); a new one started. Restart %s.", cause, name)}
	}
	return protocol.EnterPlan{Host: host, Name: name, Note: fmt.Sprintf("Herdr: %v. %s's herdr server does not answer at %s. Open its window on %s.", cause, name, at, where)}
}

// herdrIsAgentNet says whether a server with socket belongs to agent-net's own
// herdr session, so the daemon may replace it. The owner's server is never
// restarted (decision 0154).
func (d *Daemon) herdrIsAgentNet(bin, socket string, server herdrPane) bool {
	if d.isAgentNetHerdr(bin, socket) || server.session == agentNetHerdrSession {
		return true
	}
	dir := filepath.Dir(socket)
	return filepath.Base(dir) == agentNetHerdrSession && filepath.Base(filepath.Dir(dir)) == "sessions"
}

// AttachClientsViewing says, for each `claude attach` client pid, whether the
// owner is looking at it (idle compaction, decision 0078). A client is viewed
// when it runs outside herdr, or in a herdr pane that herdr reports as focused.
// A client in an unfocused pane is not. When herdr cannot say where a client
// is, the owner may be looking at it, so it counts as viewed.
//
// One scan costs one `pane list` per herdr server and at most one
// `pane process-info` per pane, however many clients there are.
func (d *Daemon) AttachClientsViewing(pids []int) map[int]bool {
	type server struct {
		bin, socket string
		panes       []herdrPaneInfo
		ok          bool
		procs       map[string]map[int]bool // pane -> its pids, read once
	}
	servers := map[string]*server{}
	holds := func(sv *server, pane string, chain map[int]bool) bool {
		set, seen := sv.procs[pane]
		if !seen {
			set = map[int]bool{}
			for _, p := range d.herdrPaneProcesses(sv.bin, sv.socket, pane) {
				set[p] = true
			}
			sv.procs[pane] = set
		}
		for p := range set {
			if chain[p] {
				return true
			}
		}
		return false
	}
	out := make(map[int]bool, len(pids))
	for _, pid := range pids {
		out[pid] = true // unless a focused:false pane is found below
		h, found := findHerdrPane(pid)
		fromServer := false
		if !found {
			h, found = findHerdrServer(pid)
			fromServer = found
		}
		if !found {
			continue // outside herdr
		}
		key := h.bin + "|" + h.socket + "|" + h.session
		sv := servers[key]
		if sv == nil {
			sv = &server{procs: map[string]map[int]bool{}}
			servers[key] = sv
			if bin := d.paneHerdr(h); bin != "" {
				sv.bin, sv.socket = bin, h.socket
				if fromServer {
					var err error
					sv.panes, sv.socket, err = d.herdrPanesFromServer(bin, h)
					sv.ok = err == nil
				} else if panes, err := d.herdrPanes(bin, h.socket); err == nil {
					sv.panes, sv.ok = panes, true
				}
			}
		}
		if !sv.ok {
			continue
		}
		// The pane in the environment is where the client started; a moved pane
		// has a new ID, so look at the other panes only if it no longer holds it.
		chain := pidChain(pid)
		for _, own := range []bool{true, false} {
			done := false
			for _, p := range sv.panes {
				if (p.PaneID == h.id) == own && holds(sv, p.PaneID, chain) {
					out[pid], done = p.Focused, true
					break
				}
			}
			if done {
				break
			}
		}
	}
	return out
}
