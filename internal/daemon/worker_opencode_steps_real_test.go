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

// requireOSSandboxRuns fails the test when the OS sandbox cannot run here. The
// test is an explicit real check, so a skip would hide that the sandbox was not
// on, the case this test is for.
func requireOSSandboxRuns(t *testing.T) {
	t.Helper()
	if err := osSandboxReady(); err != nil {
		t.Fatalf("the OS sandbox must be on for this real check, but it cannot run here: %v", err)
	}
}

// runRealOpenCodeStart starts a worker of the real OpenCode and waits until the
// daemon refuses it. With sandboxed, the worker runs in the OS sandbox, as an
// OpenCode worker does by default. With cutSocket, the daemon's socket file goes
// as soon as the worker's OpenCode process runs, so the plugin cannot reach the
// daemon. It returns the refusal the daemon logged, the plugin's steps as they
// were while the worker's folder still existed (the folder goes with the
// refusal), and the daemon's socket path.
func runRealOpenCodeStart(t *testing.T, bin string, sandboxed, cutSocket bool) (string, []byte, string) {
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

	// The start call stays open until the worker is up or refused, so it runs
	// in the background. The refusal is read from the daemon log, which needs
	// no socket: the helper that waits for the worker's task dials the socket.
	go func() {
		w.cli.callWithin(scaled(2*time.Minute), "worker_start", protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1", Task: "x", Isolation: protocol.IsolationNone})
	}()
	var dir string
	eventually(t, "the worker's OpenCode process runs", func() bool {
		w.d.wmu.Lock()
		defer w.d.wmu.Unlock()
		for _, wk := range w.d.workers {
			if wk.harness == "opencode" && wk.pid != 0 {
				dir = wk.dir
				return true
			}
		}
		return false
	})
	if cutSocket {
		// The plugin loads once the process runs and reads the session file, so
		// the socket goes before its connect.
		if err := os.Remove(w.d.cfg.SocketPath); err != nil {
			t.Fatal(err)
		}
	}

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
	return refused[len(refused)-1], steps, w.d.cfg.SocketPath
}

// The real OpenCode and the real agent-net plugin, inside the OS sandbox, with
// the daemon's socket file removed while the worker starts. The plugin then
// cannot reach the daemon. The refusal must name that connect error, and must
// not send the owner to setup, because the plugin did load. The steps must
// still reach the daemon: the sandbox binds the worker's folder read-only.
func TestOpenCodeWorkerNamesSocketFailureRealServer(t *testing.T) {
	bin := throwawayOpenCodeHome(t)
	requireOSSandboxRuns(t)
	for _, res := range []agentfiles.Result{agentfiles.SyncOpencode(), agentfiles.SyncOpencodeTools()} {
		if res.Err != nil {
			t.Fatalf("%s: %v", res.Name, res.Err)
		}
	}
	refusal, steps, socket := runRealOpenCodeStart(t, bin, true, true)
	if !strings.Contains(refusal, "socket connect failed (attempt ") || !strings.Contains(refusal, "connect ENOENT "+socket) {
		t.Errorf("refusal does not name the connect error: %s", refusal)
	}
	if strings.Contains(refusal, "agent-net setup") {
		t.Errorf("refusal sends the owner to setup, but the plugin loaded: %s", refusal)
	}
	if !strings.Contains(string(steps), "the plugin loaded") || !strings.Contains(string(steps), "connect ENOENT "+socket) {
		t.Errorf("steps file:\n%s", steps)
	}
	t.Logf("refusal: %s", refusal)
	t.Logf("steps file:\n%s", steps)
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
	refusal, steps, _ := runRealOpenCodeStart(t, bin, false, false)
	if len(steps) != 0 {
		t.Errorf("a plugin that cannot load wrote steps:\n%s", steps)
	}
	if !strings.Contains(refusal, "agent-net test: the plugin cannot load") || !strings.Contains(refusal, "agent-net setup") {
		t.Errorf("refusal does not name OpenCode's error and keep the setup hint: %s", refusal)
	}
	t.Logf("refusal: %s", refusal)
}
