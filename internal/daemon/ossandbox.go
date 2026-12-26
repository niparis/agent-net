package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The OS sandbox of a worker (hardening plan W7, docs/design/worker-os-sandbox.md,
// decision 0171 phase 4b, and decision 0197 for what it allows).
//
// A wrapper around the whole harness process of a Pi, OpenCode or agy worker. It is
// on by default (decision of 2026-11-17); node.json on the machine that runs
// the worker can turn it off for a project (workers.os_sandbox_off). It keeps
// one rule: the worker writes only in its worktree, its own temp folder, its
// caches, the repository's git folder (but not its config and hooks) and the
// agent-net socket folder. Reads, the network, loopback ports and unix sockets
// are all open, and nothing is hidden, except that the shared Codex app
// server's control socket is closed (codexControlPaths). On Linux it is
// bubblewrap with the host read-only and those folders bound writable; on macOS it is a sandbox-exec profile built from the same
// policy (ossandbox_seatbelt.go).
//
// agy is wrapped too, although it has a sandbox of its own: on the owner's
// machines agy's terminal sandbox cannot run a command (on Linux the exec of
// the shell fails, on macOS a Nix shell is not permitted), so agy workers ran
// their commands with BypassSandbox and nothing held the fence. Inside the
// wrapper agy runs without its own --sandbox.
//
// Codex keeps its own sandbox and is not wrapped; it gets the same writable
// folders (workerFence). A Claude worker is `claude
// --bg`, which runs the session in Claude Code's own background service,
// outside any wrapper: with the switch on, it is refused. Its own Bash sandbox
// gets the same folders (claudeWorkerSandbox).
//
// Never a silent start without the sandbox: when the sandbox is on and the
// wrapper cannot be used, the start is refused with the reason and the fix.

// osSandboxMarker is the file in a worker's private folder that records the
// wrapper it was started in, so its follow-ups and a daemon restart keep it.
const osSandboxMarker = "os-sandbox"

// projectList is a list of project names in node.json. "*", as the value or
// as an item, means every project.
type projectList []string

func (p *projectList) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*p = projectList{one}
		return nil
	}
	var list []string
	if err := json.Unmarshal(b, &list); err != nil {
		return errors.New(`a list of project names, or "*" for every project`)
	}
	*p = list
	return nil
}

// osSandboxMode is how node.json treats the OS sandbox for one project.
type osSandboxMode int

const (
	osSandboxDefault  osSandboxMode = iota // on for Pi, OpenCode and agy, as nothing was set
	osSandboxExplicit                      // listed in workers.os_sandbox: on for every harness it can wrap, and the rest refused
	osSandboxOff                           // listed in workers.os_sandbox_off: no wrapper
)

func inProjectList(list []string, project string) bool {
	for _, p := range list {
		if p == "*" || strings.EqualFold(p, project) {
			return true
		}
	}
	return false
}

// osSandboxMode tells how node.json treats the OS sandbox for project. A
// project in both lists is off: turning it off is the owner's last word.
func (s WorkerSettings) osSandboxMode(project string) osSandboxMode {
	switch {
	case inProjectList(s.OSSandboxOff, project):
		return osSandboxOff
	case inProjectList(s.OSSandbox, project):
		return osSandboxExplicit
	}
	return osSandboxDefault
}

// osSandboxDecide is the rule for one start: the wrapper's name, "" when the
// worker runs without it, or the refusal. A worker that was started in the
// wrapper before comes here as osSandboxExplicit; ready checks the tool on
// this machine.
func osSandboxDecide(mode osSandboxMode, harness, level string, ready func() error) (string, error) {
	return osSandboxDecideOn(OSSandboxDefaultOn, mode, harness, level, ready)
}

// osSandboxHarness tells whether the wrapper runs the workers of harness.
func osSandboxHarness(harness string) bool {
	return harness == "pi" || harness == "opencode" || harness == "agy" || harness == "cursor"
}

// osSandboxRequired tells whether a Pi, OpenCode or agy worker of a project must
// run in the wrapper: the project is listed, or nothing was set and this OS
// has the sandbox on by default.
func osSandboxRequired(defaultOn bool, mode osSandboxMode) bool {
	return mode == osSandboxExplicit || (mode == osSandboxDefault && defaultOn)
}

// osSandboxDecideOn is osSandboxDecide for an OS whose default is defaultOn.
// Where the default is off (a Mac before 2026-11-17), a Pi or OpenCode worker
// of a project that is not listed runs without the wrapper, and says so; the
// marker it reports is kept for records of that time.
func osSandboxDecideOn(defaultOn bool, mode osSandboxMode, harness, level string, ready func() error) (string, error) {
	if mode == osSandboxOff {
		return "", nil
	}
	if mode == osSandboxDefault && !defaultOn {
		if harness == "pi" || harness == "opencode" {
			return protocol.OSSandboxNoneMacOS, nil
		}
		return "", nil
	}
	where := "the OS sandbox is on by default for Pi, OpenCode, agy and cursor workers"
	if mode == osSandboxExplicit {
		where = "this project has the OS sandbox on (workers.os_sandbox in node.json on this machine)"
	}
	const off = `or turn it off for this project with "os_sandbox_off": ["<project>"] under "workers" in node.json on this machine (then the worker runs without an OS sandbox)`
	switch harness {
	case "codex":
		return "", nil // its own sandbox, inside
	case "claude":
		if mode == osSandboxDefault {
			return "", nil // Claude Code's own sandbox settings, set per worker
		}
		return "", fmt.Errorf("%s, and it cannot wrap a Claude worker: `claude --bg` runs the session in Claude Code's own background service, outside any wrapper. Use a Pi, OpenCode, agy, cursor or Codex worker, or take the project out of workers.os_sandbox", where)
	case "pi", "opencode", "agy", "cursor":
	default:
		if mode == osSandboxDefault {
			return "", nil
		}
		return "", fmt.Errorf("%s, and it cannot wrap %s workers; or take the project out of workers.os_sandbox", where, harness)
	}
	if err := ready(); err != nil {
		return "", fmt.Errorf("%s, but it cannot run here: %v. The worker was not started without it; %s", where, err, off)
	}
	return osSandboxName, nil
}

// OSSandboxOffEverywhere tells whether node.json turns the OS sandbox off for
// every project.
func OSSandboxOffEverywhere(s WorkerSettings) bool { return containsString(s.OSSandboxOff, "*") }

// OSSandboxCheck is the check that setup runs: the wrapper's name when a Pi,
// OpenCode or agy worker can run in the OS sandbox on this machine, else the reason
// and the fix.
func OSSandboxCheck() (string, error) {
	if err := osSandboxReady(); err != nil {
		return "", err
	}
	return osSandboxName, nil
}

// osSandboxChoice applies osSandboxDecide with this daemon's settings.
// recorded is true for a worker that already ran in the wrapper. A Claude
// worker has no wrapper of its own; its mark says when Claude Code's sandbox
// lacks a tool here (claude_sandbox.go).
func (d *Daemon) osSandboxChoice(project, harness, level string, recorded bool) (string, error) {
	ready := osSandboxReady
	if d.cfg.testOSSandboxReady != nil {
		ready = d.cfg.testOSSandboxReady
	}
	mode := d.cfg.Workers.osSandboxMode(project)
	if recorded {
		mode = osSandboxExplicit
	}
	name, err := osSandboxDecide(mode, harness, level, ready)
	if err != nil || name != "" || harness != "claude" {
		return name, err
	}
	return d.claudeSandboxState(), nil
}

// readOSSandboxMarker returns the wrapper recorded in a worker's folder.
func readOSSandboxMarker(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, osSandboxMarker))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// mountPair binds Src at Dst.
type mountPair struct{ Src, Dst string }

// osSandboxPolicy is what the wrapper of one worker allows (decision 0197):
// writes only in Writable, no connect to Closed, everything else open. Paths
// are absolute and resolved.
type osSandboxPolicy struct {
	Writable []string    // bound writable at the same path
	ReadOnly []mountPair // bound read-only over the writable ones: owner files and the git config and hooks
	Closed   []string    // sockets, or folders of them, that the worker must not reach
	Dir      string      // the working folder
	Tmp      string
}

// bwrapArgs is the bubblewrap command line that runs bin with args under p.
// The host network is shared, so loopback ports and unix sockets work. A
// closed folder gets an empty one over it, a closed socket the null device.
//
// Not used on purpose: --die-with-parent (a worker outlives the daemon, which
// finds it again after a restart; the flag would kill it on every restart),
// --new-session (the daemon already starts bwrap in a session of its own with
// no terminal; a second session would take the harness out of the process
// group that the daemon stops) and --as-pid-1 (a harness as PID 1 of the
// namespace would ignore the daemon's SIGTERM).
func bwrapArgs(p osSandboxPolicy, bin string, args []string) []string {
	a := []string{"--unshare-all", "--share-net", "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc"}
	if p.Tmp != "" {
		a = append(a, "--bind", p.Tmp, "/tmp")
	}
	for _, w := range p.Writable {
		a = append(a, "--bind", w, w)
	}
	for _, r := range p.ReadOnly {
		a = append(a, "--ro-bind", r.Src, r.Dst)
	}
	for _, c := range p.Closed {
		switch {
		case isDir(c):
			a = append(a, "--tmpfs", c)
		case fileExists(c): // a missing path cannot be a mount point
			a = append(a, "--ro-bind", os.DevNull, c)
		}
	}
	if p.Dir != "" {
		a = append(a, "--chdir", p.Dir)
	}
	a = append(a, "--", bin)
	return append(a, args...)
}

// osSandboxInput is what the daemon found out about one worker start.
type osSandboxInput struct {
	WorkerDir string      // the worker's private folder
	Path      string      // the working folder (the worktree)
	Roots     []string    // the folders every worker may write (workerFence)
	RootsRO   []string    // read-only inside Roots: the git config and hooks
	State     []string    // the harness's writable private state
	StateRO   []mountPair // owner files bound read-only into the private state
	SocketDir string      // the folder with the agent-net socket
	Socket    string      // the socket file in SocketDir
	Closed    []string    // sockets the worker must not reach (codexControlPaths)
}

// buildOSSandboxPolicy turns the facts of a start into the wrapper's policy.
// The socket folder is bound as a folder, not the socket file: the daemon
// makes a new socket at every restart, and a file bind would keep the dead one.
func buildOSSandboxPolicy(in osSandboxInput) osSandboxPolicy {
	p := osSandboxPolicy{Dir: in.Path, ReadOnly: in.StateRO, Closed: in.Closed, Tmp: osSandboxTmp(in.WorkerDir)}
	for _, r := range in.RootsRO {
		p.ReadOnly = append(p.ReadOnly, mountPair{r, r})
	}
	for _, w := range append(append(append([]string{in.Path, osSandboxTmp(in.WorkerDir)}, in.Roots...), in.State...), in.SocketDir) {
		if w != "" && !containsString(p.Writable, w) {
			p.Writable = append(p.Writable, w)
		}
	}
	return p
}

// osSandboxTmp is the worker's own temp folder: TMPDIR inside the wrapper.
func osSandboxTmp(workerDir string) string { return filepath.Join(workerDir, "tmp") }

// underAny tells whether path is one of dirs or below one of them.
func underAny(path string, dirs []string) bool {
	for _, d := range dirs {
		if path == d || strings.HasPrefix(path, strings.TrimSuffix(d, "/")+"/") {
			return true
		}
	}
	return false
}

// resolved is the absolute path with symlinks resolved, or the cleaned path
// when it cannot be resolved.
func resolved(p string) string {
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// osSandboxWrap prepares the private folders of a worker that runs in the
// wrapper and returns the command to run in place of bin and args, with the
// environment the harness needs inside. It records the wrapper in the
// worker's folder.
func (d *Daemon) osSandboxWrap(w *worker, bin string, args, env []string) (string, []string, []string, error) {
	var tool string
	if d.cfg.testOSSandboxWrap == nil {
		var err error
		if tool, err = osSandboxTool(); err != nil {
			return "", nil, nil, fmt.Errorf("the OS sandbox is on for this worker, but %w", err)
		}
	}
	p, set, err := d.osSandboxPrepare(w)
	if err != nil {
		return "", nil, nil, err
	}
	env = workerEnv(env, set)
	if d.cfg.testOSSandboxWrap != nil {
		tool, args = d.cfg.testOSSandboxWrap(w.id, bin, args)
		return tool, args, env, nil
	}
	return tool, osSandboxCommand(p, bin, args), env, nil
}

// osSandboxPrepare makes the private folders of a worker that runs in the
// wrapper, records the wrapper in the worker's folder, and returns the
// wrapper's policy and the environment it sets.
func (d *Daemon) osSandboxPrepare(w *worker) (osSandboxPolicy, map[string]string, error) {
	d.wmu.Lock()
	harness, name := w.harness, w.osSandbox
	d.wmu.Unlock()
	in, dir, err := d.osSandboxInputFor(w)
	if err != nil {
		return osSandboxPolicy{}, nil, err
	}
	set := osSandboxSetEnv(in)
	switch harness {
	case "pi":
		if err := d.piPrivateAgent(&in, set); err != nil {
			return osSandboxPolicy{}, nil, err
		}
	case "opencode":
		for _, sub := range []string{"data", "state"} {
			p := filepath.Join(dir, sub)
			if err := os.MkdirAll(p, 0o700); err != nil {
				return osSandboxPolicy{}, nil, err
			}
			in.State = append(in.State, resolved(p))
		}
	case "agy":
		state, err := agyStateDirs()
		if err != nil {
			return osSandboxPolicy{}, nil, err
		}
		in.State = append(in.State, state...)
	case "cursor":
		state, err := cursorStateDirs()
		if err != nil {
			return osSandboxPolicy{}, nil, err
		}
		in.State = append(in.State, state...)
	default:
		return osSandboxPolicy{}, nil, fmt.Errorf("the OS sandbox cannot wrap %s workers", harness)
	}
	if err := os.WriteFile(filepath.Join(dir, osSandboxMarker), []byte(name+"\n"), 0o600); err != nil {
		return osSandboxPolicy{}, nil, err
	}
	return buildOSSandboxPolicy(in), set, nil
}

// agyStateDirs are the folders agy itself writes while it runs, bound writable
// for an agy worker in the wrapper. ~/.gemini/antigravity-cli holds its
// conversations, the summaries database, its log, helper binaries, its login
// token and its settings, where agy adds each workspace it trusts. The login
// folder (antigravity in the user config folder: ~/.config on Linux) holds
// the scope of the login, which agy rewrites when it refreshes it. agy has no
// option to move these folders, so a worker gets the owner's own. Before, only
// the agy process wrote them, outside agy's sandbox; in the wrapper the
// commands it runs can write them too (docs/security.md).
func agyStateDirs() ([]string, error) {
	cli := filepath.Join(home(), ".gemini", "antigravity-cli")
	if err := os.MkdirAll(cli, 0o700); err != nil {
		return nil, err
	}
	dirs := []string{resolved(cli)}
	if cfg, err := os.UserConfigDir(); err == nil {
		// Bound only when it exists: bubblewrap cannot bind a missing folder, and
		// agy makes it at sign-in, before any worker runs.
		if login := filepath.Join(cfg, "antigravity"); isDir(login) {
			dirs = append(dirs, resolved(login))
		}
	}
	return dirs, nil
}

// cursorStateDirs are the folders cursor-agent writes while it runs, bound
// writable for a cursor worker in the wrapper. ~/.cursor holds its login state,
// cli-config.json and chat history. On Linux, ~/.config/cursor (or
// $XDG_CONFIG_HOME/cursor) is bound only when it exists: bubblewrap cannot bind
// a missing folder. On macOS, ~/Library/Application Support/cursor is never
// bound because on case-insensitive APFS it is the Cursor IDE's own folder.
func cursorStateDirs() ([]string, error) {
	return cursorStateDirsFor(runtime.GOOS)
}

func cursorStateDirsFor(goos string) ([]string, error) {
	h := home()
	dot := filepath.Join(h, ".cursor")
	if err := os.MkdirAll(dot, 0o700); err != nil {
		return nil, err
	}
	dirs := []string{resolved(dot)}
	if goos == "linux" {
		cfg := os.Getenv("XDG_CONFIG_HOME")
		if !filepath.IsAbs(cfg) {
			cfg = filepath.Join(h, ".config")
		}
		if login := filepath.Join(cfg, "cursor"); isDir(login) {
			dirs = append(dirs, resolved(login))
		}
	}
	return dirs, nil
}

// osSandboxInputFor collects the facts the wrapper's policy needs for a worker:
// its private folder (made, with its tmp), its worktree and the folders every
// worker may write. It also returns the private folder's path.
func (d *Daemon) osSandboxInputFor(w *worker) (osSandboxInput, string, error) {
	d.wmu.Lock()
	path, dir := w.path, w.dir
	d.wmu.Unlock()
	if dir == "" {
		dir = filepath.Join(d.cfg.StateDir, "workers", w.id)
	}
	if err := os.MkdirAll(osSandboxTmp(dir), 0o700); err != nil {
		return osSandboxInput{}, "", err
	}
	in := osSandboxInput{WorkerDir: resolved(dir), Path: resolved(path), Closed: codexControlPaths(codexHome(d.cfg))}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	f := d.workerFence(ctx, w)
	for _, r := range f.Write {
		in.Roots = append(in.Roots, resolved(r))
	}
	for _, r := range f.ReadOnly {
		in.RootsRO = append(in.RootsRO, resolved(r))
	}
	if fileExists(d.cfg.SocketPath) {
		in.SocketDir = resolved(socketDir(d.cfg.SocketPath))
		in.Socket = filepath.Join(in.SocketDir, filepath.Base(d.cfg.SocketPath))
	}
	return in, dir, nil
}

// piPrivateAgent gives a Pi worker its own agent folder. Pi takes its locks by
// making a folder next to auth.json and settings.json, so the folder must be
// writable; but Pi runs an auth.json key that starts with "!" as a shell
// command and loads code from extensions, npm, git and settings.json, so the
// owner's real folder must not be. The private folder gets a copy of the
// credentials (refreshed tokens stay in it, as for OpenCode workers), and
// every other entry of the owner's folder is bound into it read-only. The
// session folder stays the real one: the daemon reads the worker's usage there.
func (d *Daemon) piPrivateAgent(in *osSandboxInput, set map[string]string) error {
	real := os.Getenv("PI_CODING_AGENT_DIR")
	if real == "" {
		real = filepath.Join(home(), ".pi", "agent")
	}
	real = resolved(real)
	agent := filepath.Join(in.WorkerDir, "pi-agent")
	// A fresh folder at each start: the copy of the credentials is new, and no
	// mount point of an earlier start can clash with an entry of today.
	if err := os.RemoveAll(agent); err != nil {
		return err
	}
	if err := os.MkdirAll(agent, 0o700); err != nil {
		return err
	}
	sessions := resolved(d.cfg.PiSessionsDir)
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(real)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		src := filepath.Join(real, name)
		switch {
		case name == "auth.json" || name == "models-store.json":
			if err := copyPrivate(src, filepath.Join(agent, name)); err != nil {
				return fmt.Errorf("copy Pi %s: %w", name, err)
			}
		case name == "sessions" || strings.HasSuffix(name, ".lock") || strings.HasSuffix(name, ".log"):
			// sessions: bound below; locks and logs: the worker's own
		default:
			in.StateRO = append(in.StateRO, mountPair{resolved(src), filepath.Join(agent, name)})
		}
	}
	in.State = append(in.State, agent, sessions)
	set["PI_CODING_AGENT_DIR"] = agent
	set["PI_CODING_AGENT_SESSION_DIR"] = sessions
	return nil
}

// copyPrivate copies a regular file with mode 0600.
func copyPrivate(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func fileExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// osSandboxSetEnv is the environment the wrapper gives a command inside it:
// every temp folder variable names the worker's own temp folder, which the
// daemon removes with the worker.
// AGENT_NET_SOCKET names the socket file in the bound socket folder, so the
// worker finds the daemon without the public symlink and whatever the
// harness's own environment says, and finds the new socket after a restart.
func osSandboxSetEnv(in osSandboxInput) map[string]string {
	set := map[string]string{}
	for _, k := range []string{"TMPDIR", "TMP", "TEMP"} {
		set[k] = osSandboxTmp(in.WorkerDir)
	}
	set["TMPPREFIX"] = filepath.Join(osSandboxTmp(in.WorkerDir), "zsh")
	if in.Socket != "" {
		set["AGENT_NET_SOCKET"] = in.Socket
	}
	return set
}
