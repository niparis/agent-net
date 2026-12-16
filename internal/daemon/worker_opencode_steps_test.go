package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A new server forgets the steps of the one before it, so a resumed worker
// whose plugin never loads does not show steps from a run that is over.
func TestNewOpenCodeServerForgetsTheStepsOfTheOneBefore(t *testing.T) {
	dir := t.TempDir()
	steps := filepath.Join(dir, openCodePluginSteps)
	if err := os.MkdirAll(filepath.Dir(steps), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(steps, []byte("2026-12-06T15:03:19.120Z hello accepted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := forgetOpenCodePluginSteps(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(steps); !os.IsNotExist(err) {
		t.Errorf("the steps of the earlier server are still there: %v", err)
	}
	if err := forgetOpenCodePluginSteps(dir); err != nil {
		t.Errorf("a folder with no steps: %v", err)
	}
}

// The plugin writes its steps from inside the OS sandbox, where the worker's
// own folder is read-only. The steps file must sit in a folder the sandbox
// binds writable. The check uses the sandbox's own bind list, so a folder the
// sandbox stops binding fails here.
func TestOpenCodeStepsFileIsInAFolderTheOSSandboxBindsWritable(t *testing.T) {
	state := seededStateDir(t)
	d, err := New(Config{StateDir: state, SocketPath: filepath.Join(shortDir(t), "d.sock"), WorkerCache: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.st.close() })
	w := &worker{id: "w_stepsbind", harness: "opencode", project: "shop", path: t.TempDir(), permissions: protocol.WorkersSandboxed,
		osSandbox: osSandboxName, ready: make(chan struct{}), startedAt: time.Now()}
	policy, _, err := d.osSandboxPrepare(w)
	if err != nil {
		t.Fatal(err)
	}
	steps := filepath.Join(state, "workers", w.id, openCodePluginSteps)
	// The steps file is not written yet, so its folder is resolved and the
	// file name is added back.
	got := filepath.Join(resolved(filepath.Dir(steps)), filepath.Base(steps))
	if !underAny(got, policy.Writable) {
		t.Errorf("the steps file %s is not in a folder the OS sandbox binds writable: %q", steps, policy.Writable)
	}
}

// OpenCode's log gives the last three error and warning lines of its newest
// log file, without the clock and run fields: the notice must stay short.
func TestOpenCodeLogErrorsGivesTheLastThreeErrorLines(t *testing.T) {
	data := t.TempDir()
	logDir := filepath.Join(data, "opencode", "log")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	for i := 1; i <= 4; i++ {
		fmt.Fprintf(&log, "timestamp=2026-12-06T07:49:41.8%d level=INFO run=f1 message=\"step %d ok\"\n", i, i)
		level := "WARN"
		if i%2 == 0 {
			level = "ERROR"
		}
		fmt.Fprintf(&log, "timestamp=2026-12-06T07:49:41.9%d level=%s run=f1 message=\"failure %d\" http.span=7 role=server\n", i, level, i)
	}
	if err := os.WriteFile(filepath.Join(logDir, "2026-12-06T074941.log"), []byte(log.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	// Four lines are errors or warnings (failures 1 to 4); the cap keeps the last three.
	got := openCodeLogErrors(data)
	want := []string{"level=ERROR message=\"failure 2\"", "level=WARN message=\"failure 3\"", "level=ERROR message=\"failure 4\""}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("error lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A plugin that loaded and wrote its steps: the start names the step it
// stopped at, with its error. The owner is not sent to setup, because the
// plugin did load.
func TestOpenCodeWorkerNamesThePluginStepItStoppedAt(t *testing.T) {
	t.Setenv("FAKE_OC_PLUGIN_STEPS", "2026-12-06T15:03:19.120Z the plugin loaded\n"+
		"2026-12-06T15:03:19.221Z read the session file: ses_fake\n"+
		"2026-12-06T15:03:19.330Z socket connect failed (attempt 3): connect ENOENT /tmp/agent-net/daemon.sock\n")
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.StartTimeout = scaled(3 * time.Second)
	w := startWorkerNodeWithDeadline(t, g, set, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	_, err := w.start(protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"})
	if err == nil || !strings.Contains(err.Error(), "socket connect failed (attempt 3): connect ENOENT /tmp/agent-net/daemon.sock") {
		t.Fatalf("start error %v, want the last plugin step named", err)
	}
	if strings.Contains(err.Error(), "agent-net setup") {
		t.Errorf("start error %v sends the owner to setup, but the plugin loaded", err)
	}
	// The owner's feed shows only the first ~40 characters of this text at 80
	// columns, so the stage the plugin stopped at must come right after the
	// shared prefix of the message.
	if !strings.Contains(err.Error(), "refused the worker: agent-net plugin stopped at socket connect failed (attempt 3): connect ENOENT /tmp/agent-net/daemon.sock") {
		t.Errorf("start error %v: want the stage it stopped at first", err)
	}
	if got := w.logs.lines("did not register session", "connect ENOENT /tmp/agent-net/daemon.sock"); len(got) != 1 {
		t.Errorf("timeout line: %q", got)
	}
}

// A plugin that wrote no step never loaded. The start then names the error
// lines of OpenCode's own log, redacted, and keeps the setup hint.
func TestOpenCodeWorkerWithoutPluginStepsNamesOpenCodesLogAndSetup(t *testing.T) {
	t.Setenv("FAKE_OC_NOPLUGIN", "1")
	t.Setenv("FAKE_OC_LOG", "timestamp=2026-12-06T07:49:41.345Z level=INFO run=f1 message=\"service started\"\n"+
		"timestamp=2026-12-06T07:49:41.853Z level=WARN run=f1 message=\"failed to load plugin\" target=/x/agent-net.ts cause=\"Cannot find module ./tools.gen.js api_key=test-only-not-a-key-0042\"\n")
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.StartTimeout = scaled(3 * time.Second)
	w := startWorkerNodeWithDeadline(t, g, set, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	_, err := w.start(protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"})
	if err == nil || !strings.Contains(err.Error(), "failed to load plugin") || !strings.Contains(err.Error(), "agent-net setup") {
		t.Fatalf("start error %v, want OpenCode's error line and the setup hint", err)
	}
	if strings.Contains(err.Error(), "service started") || strings.Contains(err.Error(), "test-only-not-a-key-0042") {
		t.Errorf("start error %v: want only the error line, with the secret masked", err)
	}
	if got := w.logs.lines("did not register session", "it wrote no step", "failed to load plugin"); len(got) != 1 {
		t.Errorf("timeout line: %q", got)
	}
}

// The plugin rewrites a step in place, so a step that changed last can sit
// above steps reached after it. The start error names the step that changed
// last, which is the time order.
func TestOpenCodeStepsAreInTheOrderTheyLastChanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plugin-steps")
	body := "2026-12-06T15:03:19.221Z hello rejected: busy\n" +
		"2026-12-06T15:03:19.120Z the plugin loaded\n" +
		"2026-12-06T15:03:19.330Z hello accepted\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	steps := readOpenCodeSteps(path)
	if len(steps) != 3 || !strings.HasPrefix(steps[0], "the plugin loaded") || !strings.HasPrefix(steps[2], "hello accepted") {
		t.Fatalf("steps %q, want the plugin loaded first and hello accepted last", steps)
	}
}
