package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/lowprio"
	"github.com/niparis/agent-net/internal/protocol"
)

var scopeNameRE = regexp.MustCompile(`agent-net-worker-\S+\.scope`)

// fakeSystemdTools puts a busctl and a systemctl that only log their calls in
// front of PATH, and makes process 1 the given init. The real user manager is
// never reached. It returns a function that reads the calls so far.
func fakeSystemdTools(t *testing.T, init string) func() string {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	for _, tool := range []string{"busctl", "systemctl"} {
		script := "#!/bin/sh\necho " + tool + " \"$@\" >> '" + calls + "'\n"
		if err := os.WriteFile(filepath.Join(dir, tool), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	lowprio.UseFakeSystemd(t, init)
	return func() string {
		raw, _ := os.ReadFile(calls)
		return string(raw)
	}
}

// A worker the daemon starts runs in a scope of its own in the workers' slice,
// and its end stops that scope, so processes that left the worker's group die
// with it (decision 0242).
func TestWorkerRunsInItsOwnScopeAndTheEndStopsIt(t *testing.T) {
	calls := fakeSystemdTools(t, "systemd")
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1", Task: "wait"})
	pid := readFake(t, repo).Pid

	started := calls()
	scope := scopeNameRE.FindString(started)
	for _, want := range []string{"StartTransientUnit", fmt.Sprintf("PIDs au 1 %d", pid), "Slice s " + lowprio.Slice} {
		if !strings.Contains(started, want) {
			t.Errorf("busctl calls lack %q:\n%s", want, started)
		}
	}
	if scope == "" {
		t.Fatalf("no worker scope in the calls:\n%s", started)
	}

	w.cli.mustCall("worker_stop", protocol.WorkerStopRequest{Session: res.SessionID})
	eventually(t, "the end stopped the scope", func() bool {
		return strings.Contains(calls(), "systemctl --user stop --no-block "+scope)
	})
}

// A machine with no user systemd still runs the worker, and the daemon says
// once why the worker has no scope.
func TestWorkerStartsWithoutAScopeAndLogsOnce(t *testing.T) {
	calls := fakeSystemdTools(t, "bwrap")
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	for _, name := range []string{"shop", "mill"} {
		repo := newRepo(t, name)
		w.register(t, repo)
		w.mustStart(t, protocol.WorkerStartRequest{Project: name, Harness: "opencode", Model: "fake/m1", Task: "wait"})
		readFake(t, repo)
	}
	if got := calls(); got != "" {
		t.Errorf("systemd was called on a machine without a user manager:\n%s", got)
	}
	if lines := w.logs.lines("worker.scope_unavailable"); len(lines) != 1 {
		t.Errorf("want one scope_unavailable line for two workers, got %d:\n%s", len(lines), w.logs.String())
	}
}

// A Claude worker is started by Claude's background service, so the daemon
// moves the process into the scope once it knows it.
func TestClaudeWorkerRunsInItsOwnScope(t *testing.T) {
	calls := fakeSystemdTools(t, "systemd")
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	repo := newRepo(t, "shop")
	c.register(t, repo)
	c.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "claude", Model: "haiku", Task: "wait"})
	want := fmt.Sprintf("PIDs au 1 %d", readClaude(t, repo).Pid)
	if got := calls(); !strings.Contains(got, want) || scopeNameRE.FindString(got) == "" {
		t.Errorf("busctl calls lack %q and a worker scope:\n%s", want, got)
	}
}
