package daemon

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// hostedRig is a daemon whose herdr is a fake. own says whether that herdr is
// agent-net's own or the owner's. The test process plays the harness process
// that sits in the pane: its herdr variables are faked for its pid.
type hostedRig struct {
	g       *testGateway
	n       *node
	f       *fakeHerdr
	clients *fakeHerdrClients
	env     []string
}

// startHostedRig is newHostedRig with the daemon started at once.
func startHostedRig(t *testing.T, own bool, build func(*testGateway, func(*Config)) *node) *hostedRig {
	t.Helper()
	r := newHostedRig(t, own)
	r.start(build)
	return r
}

// newHostedRig makes the fake herdr and the gateway, but no daemon. A test that
// replaces a process reader calls start after it, because the daemon's
// goroutines read those package variables without a lock.
func newHostedRig(t *testing.T, own bool) *hostedRig {
	t.Helper()
	f := newFakeHerdr(t)
	ownSocket := filepath.Join(f.dir, "other.sock")
	if own {
		ownSocket = f.sock
	}
	writeExecutable(t, f.bin, `#!/bin/sh
case "$1 $2" in
 "session list") printf '{"sessions":[{"name":"agent-net","running":true,"socket_path":"`+ownSocket+`"}]}\n' ;;
 *) exit 1 ;;
esac
`)
	r := &hostedRig{f: f, clients: &fakeHerdrClients{}}
	r.env = []string{"HERDR_ENV=1", "HERDR_PANE_ID=w1:p1", "HERDR_SOCKET_PATH=" + f.sock, "HERDR_BIN_PATH=" + f.bin}
	r.g = startGateway(t, t.TempDir(), "")
	return r
}

func (r *hostedRig) start(build func(*testGateway, func(*Config)) *node) {
	r.n = build(r.g, func(c *Config) {
		c.HarnessPaths = map[string]string{"herdr": r.f.bin}
		c.testHerdrClientAttached = r.clients.check
	})
}

func agentMode(t *testing.T, n *node, sessionID string) string {
	t.Helper()
	return agentByID(t, cliClient(t, n), sessionID).Mode
}

func helloModePi(t *testing.T, n *node, native, mode string) (*localClient, string) {
	t.Helper()
	lc := dialLocal(t, n.sock)
	res := lc.mustCall("hello", map[string]any{"client": "pi", "harness": "pi", "native_id": native, "cwd": "/w/" + native,
		"status": "idle", "mode": mode})
	var r struct {
		SessionID string `json:"session_id"`
	}
	json.Unmarshal(res, &r)
	return lc, r.SessionID
}

func piNode(t *testing.T) func(*testGateway, func(*Config)) *node {
	return func(g *testGateway, mutate func(*Config)) *node {
		return startNode(t, g, nodeOpts{cmdline: "/usr/bin/pi", cfg: mutate})
	}
}

// A lasting Pi session in agent-net's herdr follows the herdr window: the
// background mark while none is attached, foreground while one is. Pi says
// "foreground" for its terminal, so the herdr answer has to win.
func TestPiSessionInAgentNetHerdrFollowsTheWindow(t *testing.T) {
	r := startHostedRig(t, true, piNode(t))
	fakeProcessEnviron(t, os.Getpid(), r.env)
	r.clients.set(false)
	lc, id := helloModePi(t, r.n, "p1", protocol.ModeForeground)
	if got := agentMode(t, r.n, id); got != protocol.ModeBackground {
		t.Fatalf("with no herdr window attached the mode is %q, want background", got)
	}
	r.clients.set(true)
	lc.mustCall("status", map[string]any{"status": "busy"})
	eventually(t, "foreground once a window is attached", func() bool {
		return agentMode(t, r.n, id) == protocol.ModeForeground
	})
	r.clients.set(false)
	lc.mustCall("status", map[string]any{"status": "idle"})
	eventually(t, "background once the window left", func() bool {
		return agentMode(t, r.n, id) == protocol.ModeBackground
	})
}

// A Pi session in the owner's own herdr keeps what Pi reports, and agent-net
// never asks that herdr about its windows (decision 0154).
func TestPiSessionInTheOwnersHerdrKeepsItsReport(t *testing.T) {
	r := startHostedRig(t, false, piNode(t))
	fakeProcessEnviron(t, os.Getpid(), r.env)
	r.clients.set(false)
	_, id := helloModePi(t, r.n, "p2", protocol.ModeForeground)
	if got := agentMode(t, r.n, id); got != protocol.ModeForeground {
		t.Fatalf("a session in the owner's herdr is %q, want what Pi said: foreground", got)
	}
	if got := r.clients.requests(); got != 0 {
		t.Fatalf("the owner's herdr got %d window checks, want none", got)
	}
}

func TestAgyHerdrModeProbeSharesPaneAndClientLookups(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "herdr")
	writeExecutable(t, bin, "#!/bin/sh\nexit 1\n")
	socket := filepath.Join(t.TempDir(), "agent-net.sock")
	ownerSocket := filepath.Join(t.TempDir(), "owner.sock")
	const firstPID, secondPID, ownerPID = 50101, 50102, 50103
	envs := map[int][]string{
		firstPID:  {"HERDR_ENV=1", "HERDR_PANE_ID=w1:p1", "HERDR_SOCKET_PATH=" + socket, "HERDR_BIN_PATH=" + bin},
		secondPID: {"HERDR_ENV=1", "HERDR_PANE_ID=w1:p2", "HERDR_SOCKET_PATH=" + socket, "HERDR_BIN_PATH=" + bin},
		ownerPID:  {"HERDR_ENV=1", "HERDR_PANE_ID=w2:p1", "HERDR_SOCKET_PATH=" + ownerSocket, "HERDR_BIN_PATH=" + bin},
	}
	lookups := map[int]int{}
	old := swapProcessEnviron(func(prev func(int) []string) func(int) []string {
		return func(pid int) []string {
			if env, ok := envs[pid]; ok {
				lookups[pid]++
				return env
			}
			return prev(pid)
		}
	})
	t.Cleanup(func() { setProcessEnviron(old) })

	clients := &fakeHerdrClients{}
	d := &Daemon{cfg: Config{testHerdrClientAttached: clients.check}}
	d.herdrOwnSocket = socket
	infos := []protocol.SessionInfo{{PID: firstPID}, {PID: secondPID}}
	d.setAgyModes(infos)
	if got := clients.requests(); got != 1 {
		t.Fatalf("the shared agent-net herdr got %d client checks, want one", got)
	}
	for _, pid := range []int{firstPID, secondPID} {
		if got := lookups[pid]; got != 1 {
			t.Errorf("pid %d pane was read %d times, want once", pid, got)
		}
	}

	clients = &fakeHerdrClients{}
	d.cfg.testHerdrClientAttached = clients.check
	d.herdrOwnSocket = ""
	infos = []protocol.SessionInfo{{PID: ownerPID}}
	d.setAgyModes(infos)
	if got := clients.requests(); got != 0 {
		t.Fatalf("the owner's herdr got %d client checks, want none", got)
	}
	if got := lookups[ownerPID]; got != 1 {
		t.Fatalf("the owner's herdr pane was read %d times, want once", got)
	}
}

// fakeCodexWindow is a `codex resume --remote unix:// <thread>` process in the
// pane. Only its argument vector is faked, as a script cannot show it. Call it
// before the daemon starts: the Codex refresh reads processList and processArgs
// without a lock, so a write after the start is a data race.
func fakeCodexWindow(t *testing.T, env []string, thread string) {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	pid := cmd.Process.Pid
	fakeProcessEnviron(t, pid, env)
	oldArgs, oldList := processArgs, processList
	processArgs = func(p int) []string {
		if p == pid {
			return []string{"/usr/bin/codex", "resume", "--remote", "unix://", thread}
		}
		return oldArgs(p)
	}
	processList = func() []int { return []int{pid} }
	t.Cleanup(func() { processArgs, processList = oldArgs, oldList })
}

func codexHostedNode(t *testing.T, f *fakeShared) func(*testGateway, func(*Config)) *node {
	return func(g *testGateway, mutate func(*Config)) *node {
		return startNode(t, g, nodeOpts{cmdline: "pi", cfg: func(c *Config) {
			c.CodexHome = f.home
			c.CodexInterval = time.Second
			mutate(c)
		}})
	}
}

// A lasting Codex thread whose window runs in agent-net's herdr is background
// while no herdr window is attached and foreground while one is. Codex itself
// cannot say, so its threads report "unknown" otherwise.
func TestCodexSessionInAgentNetHerdrFollowsTheWindow(t *testing.T) {
	f := startFakeShared(t)
	f.set(fakeThread{ID: "t-hosted", Cwd: "/work/hosted", Status: "idle", Source: "cli"})
	r := newHostedRig(t, true)
	fakeCodexWindow(t, r.env, "t-hosted")
	r.start(codexHostedNode(t, f))
	r.clients.set(false)
	cli := cliClient(t, r.n)
	eventually(t, "background with no window", func() bool {
		return codexAgents(t, cli)["/work/hosted"].Mode == protocol.ModeBackground
	})
	r.clients.set(true)
	f.notify("thread/status/changed")
	eventually(t, "foreground with a window", func() bool {
		return codexAgents(t, cli)["/work/hosted"].Mode == protocol.ModeForeground
	})
}

// A Codex thread with no window in agent-net's herdr keeps what Codex says.
func TestCodexSessionOutsideAgentNetHerdrKeepsItsReport(t *testing.T) {
	f := startFakeShared(t)
	f.set(fakeThread{ID: "t-elsewhere", Cwd: "/work/elsewhere", Status: "idle", Source: "cli"})
	r := startHostedRig(t, true, codexHostedNode(t, f))
	r.clients.set(false)
	cli := cliClient(t, r.n)
	eventually(t, "the thread is a session", func() bool { return len(codexAgents(t, cli)) == 1 })
	if got := codexAgents(t, cli)["/work/elsewhere"].Mode; got != protocol.ModeUnknown {
		t.Fatalf("a thread outside agent-net's herdr is %q, want what Codex said: unknown", got)
	}
	if got := r.clients.requests(); got != 0 {
		t.Fatalf("herdr was asked %d times for a session that is not in it", got)
	}
}
