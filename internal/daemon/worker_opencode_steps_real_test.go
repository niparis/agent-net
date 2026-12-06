package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/agentfiles"
	"github.com/niparis/agent-net/internal/protocol"
)

// throwawayOpenCodeHome points HOME and the XDG folders at a throwaway folder,
// so OpenCode, its plugin folder and the worker's credentials all live under
// it. It returns the OpenCode binary, and skips the test without one.
func throwawayOpenCodeHome(t *testing.T) string {
	t.Helper()
	if os.Getenv("AGENT_NET_TEST_REAL_OPENCODE") != "1" {
		t.Skip("set AGENT_NET_TEST_REAL_OPENCODE=1 to run the real OpenCode check")
	}
	bin, err := exec.LookPath("opencode")
	if err != nil {
		t.Skip("opencode is not on PATH")
	}
	home := shortDir(t)
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		dir := filepath.Join(home, strings.ToLower(key))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(key, dir)
	}
	if err := os.MkdirAll(agentfiles.OpencodeDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin
}

// skipWithoutOSSandbox skips the test when the OS sandbox cannot run here, and
// names the reason. The skip is printed in the test output, so the run never
// passes silently without the sandbox.
func skipWithoutOSSandbox(t *testing.T) {
	t.Helper()
	if err := osSandboxReady(); err != nil {
		t.Skipf("the OS sandbox cannot run here, so the sandboxed worker cannot be checked: %v", err)
	}
}

// sandboxSocketPath is the socket file a sandboxed worker's plugin dials. It
// mirrors osSandboxInputFor: the OS sandbox sets AGENT_NET_SOCKET to the daemon's
// socket file in its bound socket folder, and the public path is only a symlink
// to that file (listenLocal).
func sandboxSocketPath(public string) string {
	return filepath.Join(resolved(socketDir(public)), filepath.Base(public))
}

// realStart is what a real OpenCode start left behind when the daemon refused it.
type realStart struct {
	refusal string // the refusal line the daemon logged
	steps   []byte // the plugin's steps, read while the worker's folder still existed
	sandbox string // the OS sandbox the daemon recorded for the worker, "" without one
	dialed  string // the socket path the plugin dials
}

// runRealOpenCodeStart starts a worker of the real OpenCode and waits until the
// daemon refuses it. With sandboxed, the worker runs in the OS sandbox, as an
// OpenCode worker does by default. With cutSocket, the daemon's socket file is
// removed before the start, so the plugin can never connect, whatever the
// machine's speed. The test's own connection was made by startWorkerNode before
// the removal and stays open, so the start call still reaches the daemon.
func runRealOpenCodeStart(t *testing.T, bin string, sandboxed, cutSocket bool) realStart {
	t.Helper()
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.StartTimeout = scaled(20 * time.Second)
	if sandboxed {
		set.OSSandbox = []string{"shop"}
	}
	w := startWorkerNode(t, g, set, func(c *Config) { c.HarnessPaths = map[string]string{"opencode": bin} })
	repo := newRepo(t, "shop")
	w.register(t, repo)

	dialed := w.d.cfg.SocketPath
	if sandboxed {
		dialed = sandboxSocketPath(dialed)
	}
	if cutSocket {
		if err := os.Remove(socketFile(w.d.cfg.SocketPath)); err != nil {
			t.Fatal(err)
		}
	}

	// The start call stays open until the worker is up or refused, so it runs
	// in the background. The refusal is read from the daemon log.
	go func() {
		w.cli.callWithin(scaled(2*time.Minute), "worker_start", protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1", Task: "x", Isolation: protocol.IsolationNone})
	}()
	var dir, sandbox string
	eventually(t, "the worker's OpenCode process runs", func() bool {
		w.d.wmu.Lock()
		defer w.d.wmu.Unlock()
		for _, wk := range w.d.workers {
			if wk.harness == "opencode" && wk.pid != 0 {
				dir, sandbox = wk.dir, wk.osSandbox
				return true
			}
		}
		return false
	})

	var refused []string
	var steps []byte
	deadline := time.Now().Add(scaled(90 * time.Second))
	for len(refused) == 0 {
		if b, err := os.ReadFile(filepath.Join(dir, openCodePluginSteps)); err == nil {
			steps = b
		}
		refused = w.logs.lines("worker.refused", "project=shop")
		if len(refused) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the start was never refused; daemon log:\n%s", strings.Join(w.logs.lines(), "\n"))
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Logf("daemon log: %v", w.logs.lines("did not register session"))
	return realStart{refusal: refused[len(refused)-1], steps: steps, sandbox: sandbox, dialed: dialed}
}

// The real OpenCode and the real agent-net plugin, inside the OS sandbox, with
// the daemon's socket file removed before the worker starts. The plugin then
// cannot reach the daemon. The refusal must name that connect error, and must
// not send the owner to setup, because the plugin did load. The steps must
// still reach the daemon: the sandbox binds the worker's folder read-only.
func TestOpenCodeWorkerNamesSocketFailureRealServer(t *testing.T) {
	bin := throwawayOpenCodeHome(t)
	skipWithoutOSSandbox(t)
	for _, res := range []agentfiles.Result{agentfiles.SyncOpencode(), agentfiles.SyncOpencodeTools()} {
		if res.Err != nil {
			t.Fatalf("%s: %v", res.Name, res.Err)
		}
	}
	start := runRealOpenCodeStart(t, bin, true, true)
	if start.sandbox != osSandboxName {
		t.Fatalf("the worker ran in the OS sandbox %q, want %q", start.sandbox, osSandboxName)
	}
	if !strings.Contains(start.refusal, "socket connect failed (attempt ") || !strings.Contains(start.refusal, "connect ENOENT "+start.dialed) {
		t.Errorf("refusal does not name the connect error: %s", start.refusal)
	}
	if strings.Contains(start.refusal, "agent-net setup") {
		t.Errorf("refusal sends the owner to setup, but the plugin loaded: %s", start.refusal)
	}
	if !strings.Contains(string(start.steps), "the plugin loaded") || !strings.Contains(string(start.steps), "connect ENOENT "+start.dialed) {
		t.Errorf("steps file:\n%s", start.steps)
	}
	t.Logf("refusal: %s", start.refusal)
	t.Logf("steps file:\n%s", start.steps)
}

// A plugin that cannot load writes no step. The refusal then names the error
// line OpenCode logged, and keeps the setup hint.
func TestOpenCodeWorkerWithBrokenPluginNamesOpenCodesLogRealServer(t *testing.T) {
	bin := throwawayOpenCodeHome(t)
	if err := os.MkdirAll(filepath.Dir(agentfiles.OpencodePluginPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agentfiles.OpencodePluginPath(), []byte("throw new Error(\"agent-net test: the plugin cannot load\");\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	start := runRealOpenCodeStart(t, bin, false, false)
	if len(start.steps) != 0 {
		t.Errorf("a plugin that cannot load wrote steps:\n%s", start.steps)
	}
	if !strings.Contains(start.refusal, "agent-net test: the plugin cannot load") || !strings.Contains(start.refusal, "agent-net setup") {
		t.Errorf("refusal does not name OpenCode's error and keep the setup hint: %s", start.refusal)
	}
	t.Logf("refusal: %s", start.refusal)
}
