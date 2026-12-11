package daemon

import (
	"encoding/json"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// fakeHerdrClients stands for herdr's answer about a herdr window. herdr
// exposes it only through client.window_title.clear, which the real daemon
// runs; the test injects the answer so it needs no socket.
type fakeHerdrClients struct {
	mu       sync.Mutex
	attached bool
	asked    int
}

func (f *fakeHerdrClients) set(attached bool) {
	f.mu.Lock()
	f.attached = attached
	f.mu.Unlock()
}

func (f *fakeHerdrClients) check(string) (bool, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked++
	return f.attached, true
}

func (f *fakeHerdrClients) requests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asked
}

func TestAgyModeFor(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		hosted, attached, known, tty bool
		want                         string
	}{
		{"hosted with a window", true, true, true, true, protocol.ModeForeground},
		{"hosted with no window", true, false, true, true, protocol.ModeBackground},
		{"hosted and herdr cannot say", true, false, false, true, protocol.ModeUnknown},
		{"elsewhere with a terminal", false, false, false, true, protocol.ModeForeground},
		{"elsewhere with no terminal", false, false, false, false, protocol.ModeUnknown},
	} {
		got := agyModeFor(tc.hosted, tc.attached, tc.known, tc.tty)
		if got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
		if got == "" || !protocol.ValidMode(got) {
			t.Errorf("%s: %q is not a reported mode", tc.name, got)
		}
	}
}

func (r *agyHerdrRig) mode(t *testing.T) string {
	t.Helper()
	a := r.adapter()
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.peers["main"].Mode
}

// A lasting agy session in agent-net's herdr follows the herdr window: the
// background mark while no window is attached, foreground while one is, in the
// same discovery pass that already runs.
func TestAgySessionInAgentNetHerdrFollowsTheClient(t *testing.T) {
	clients := &fakeHerdrClients{}
	r := startAgyInHerdrCfg(t, true, func(c *Config) { c.testHerdrClientAttached = clients.check })
	clients.set(false)
	r.hook(t, "SessionStart", false)
	r.settle(t)
	if got := r.mode(t); got != protocol.ModeBackground {
		t.Fatalf("with no herdr window attached the mode is %q, want background", got)
	}
	clients.set(true)
	r.adapter().refresh()
	if got := r.mode(t); got != protocol.ModeForeground {
		t.Fatalf("with a herdr window attached the mode is %q, want foreground", got)
	}
	clients.set(false)
	r.adapter().refresh()
	if got := r.mode(t); got != protocol.ModeBackground {
		t.Fatalf("after the herdr window left the mode is %q, want background", got)
	}
}

// A session in the owner's own herdr already has a terminal. agent-net reads
// that server only, so it never asks it whether a client is attached.
func TestAgySessionInTheOwnersHerdrIsForeground(t *testing.T) {
	clients := &fakeHerdrClients{}
	r := startAgyInHerdrCfg(t, false, func(c *Config) { c.testHerdrClientAttached = clients.check })
	r.hook(t, "SessionStart", false)
	r.settle(t)
	if got := r.mode(t); got != protocol.ModeForeground {
		t.Fatalf("a session in the owner's herdr is %q, want foreground", got)
	}
	if got := clients.requests(); got != 0 {
		t.Fatalf("the owner's herdr got %d client checks, want none", got)
	}
}

// An agy session outside herdr keeps a mode: foreground with a terminal, and
// unknown without one, never a blank value.
func TestAgySessionOutsideHerdrKeepsAMode(t *testing.T) {
	old := swapProcessEnviron(func(func(int) []string) func(int) []string {
		return func(int) []string { return nil }
	})
	t.Cleanup(func() { setProcessEnviron(old) })
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	cwd := t.TempDir()
	cmd := fakeAgyWithoutTerminal(t, cwd)
	raw, _ := json.Marshal(map[string]any{"conversationId": "main", "event": "SessionStart", "workspacePaths": []string{cwd}})
	if _, err := n.d.antigravityHook(raw, cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	a := n.d.adapters["agy"].(*agyAdapter)
	a.refresh()
	a.mu.Lock()
	mode := a.peers["main"].Mode
	a.mu.Unlock()
	if mode != protocol.ModeUnknown {
		t.Fatalf("an agy session with no terminal is %q, want unknown", mode)
	}
}

// fakeAgyWithoutTerminal is an agy process with no controlling terminal.
func fakeAgyWithoutTerminal(t *testing.T, cwd string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("bash", "-c", "exec -a agy /bin/cat")
	cmd.Dir = cwd
	cmd.Env = os.Environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	eventually(t, "fake agy process", func() bool {
		args := osProcessArgs(cmd.Process.Pid)
		return len(args) > 0 && args[0] == "agy"
	})
	return cmd
}
