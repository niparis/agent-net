package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/testpty"
	"github.com/niparis/agent-net/internal/testsock"
)

func TestProjectWorkerRulesBoundedAndClean(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".agent-net"), 0755); err != nil {
		t.Fatal(err)
	}
	data := "rule\x00\x1b\n" + strings.Repeat("x", 9000)
	if err := os.WriteFile(filepath.Join(repo, ".agent-net", "worker.md"), []byte(data), 0644); err != nil {
		t.Fatal(err)
	}
	rules := projectWorkerRules(repo)
	if len(rules) > 8192 || strings.ContainsAny(rules, "\x00\x1b") || !strings.HasPrefix(rules, "rule\n") {
		t.Fatalf("unclean or unbounded rules: %q", rules[:10])
	}
}

func TestWorkerBaseAndProjectRules(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, WorkerSettings{}, nil)
	repo := newRepo(t, "shop")
	gitIn(t, repo, "checkout", "-q", "-b", "feature")
	if err := os.WriteFile(filepath.Join(repo, "feature"), []byte("feature"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".agent-net"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agent-net", "worker.md"), []byte("Use the project rules."), 0644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", "feature", ".agent-net/worker.md")
	gitIn(t, repo, "commit", "-q", "-m", "feature")
	gitIn(t, repo, "checkout", "-q", "main")
	w.register(t, repo)
	if err := g.gw.Store().SetCharter("shop", "purpose", "Sells things.", "owner"); err != nil {
		t.Fatal(err)
	}
	res, err := w.startDefault(protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "do work", Base: "feature"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(res.Worktree, "feature")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Task.Body, "Project rules for workers\n\nUse the project rules.") {
		t.Fatalf("missing project rules: %s", res.Task.Body)
	}
	charter := strings.Index(res.Task.Body, "Charter of shop\npurpose: Sells things.")
	rules := strings.Index(res.Task.Body, "Project rules for workers")
	task := strings.Index(res.Task.Body, "\n\nTask:\ndo work")
	if charter < 0 || !(rules < charter && charter < task) {
		t.Fatalf("the charter is not after the rules and before the task: %s", res.Task.Body)
	}
	for _, base := range []string{"--help", "missing", "bad name"} {
		if _, err := w.startDefault(protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x", Base: base}); err == nil {
			t.Errorf("base %q accepted", base)
		}
	}
}

// The brief carries the rules the worker's own worktree holds. A stale copy in
// the project folder, not committed, does not reach a worker in a worktree. A
// worker with no worktree reads the project folder.
func TestWorkerRulesComeFromItsWorktree(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, WorkerSettings{}, nil)
	repo := newRepo(t, "shop")
	writeRules := func(text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(repo, ".agent-net"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, ".agent-net", "worker.md"), []byte(text), 0644); err != nil {
			t.Fatal(err)
		}
	}
	writeRules("Use the committed rules.")
	gitIn(t, repo, "add", ".agent-net/worker.md")
	gitIn(t, repo, "commit", "-q", "-m", "rules")
	writeRules("Use the stale local rules.")
	w.register(t, repo)

	res, err := w.startDefault(protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "do work"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Worktree == "" {
		t.Fatal("the default start made no worktree")
	}
	if !strings.Contains(res.Task.Body, "Project rules for workers\n\nUse the committed rules.") || strings.Contains(res.Task.Body, "stale local rules") {
		t.Fatalf("the brief does not carry the worktree's rules: %s", res.Task.Body)
	}

	res, err = w.startDefault(protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "do work", Isolation: protocol.IsolationNone})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Task.Body, "Project rules for workers\n\nUse the stale local rules.") {
		t.Fatalf("a worker with no worktree did not read the project folder: %s", res.Task.Body)
	}
}

func TestWorkerBriefReportsFailedFetch(t *testing.T) {
	t.Setenv("GIT_AUTHOR_DATE", "2026-01-02T03:04:05Z")
	t.Setenv("GIT_COMMITTER_DATE", "2026-01-02T03:04:05Z")
	repo, bare, other := baseTestRepo(t)
	tip := baseTestCommit(t, other, "landed.txt")
	gitIn(t, other, "push", "-q", "origin", "main")
	gitIn(t, repo, "fetch", "-q", "origin")
	if err := os.RemoveAll(bare); err != nil {
		t.Fatal(err)
	}
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, WorkerSettings{}, nil)
	w.register(t, repo)
	res, err := w.startDefault(protocol.WorkerStartRequest{Model: "fake/m1", Project: "origin", Harness: "opencode", Task: "do work"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Task.Body, "Fetch of origin/main failed") || !strings.Contains(res.Task.Body, tip) {
		t.Fatalf("brief does not report the base: %s", res.Task.Body)
	}
	if out := os.Getenv("AGENT_NET_WORKER_BASE_PROOF"); out != "" {
		captureWorkerBaseProof(t, res.Task.Body, tip, out)
	}
}

// captureWorkerBaseProof shows the delivered brief in a private terminal.
func captureWorkerBaseProof(t *testing.T, brief, tip, output string) {
	t.Helper()
	testsock.Skip(t)
	testpty.Skip(t)
	tmux := os.Getenv("AGENT_NET_TMUX_BIN")
	if !filepath.IsAbs(tmux) {
		t.Fatal("set AGENT_NET_TMUX_BIN to the tmux executable")
	}
	root := shortDir(t)
	briefPath := filepath.Join(root, "brief.txt")
	if err := os.WriteFile(briefPath, []byte(brief+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(root, "tmux.sock")
	run := func(args ...string) (string, error) {
		cmd := exec.Command(tmux, append([]string{"-f", "/dev/null", "-S", socket}, args...)...)
		cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC", "TERM=xterm-256color")
		data, err := cmd.CombinedOutput()
		return string(data), err
	}
	if data, err := run("new-session", "-d", "-x", "120", "-y", "34", "-s", "proof", "/usr/bin/less", "+/Fetch of origin/main failed", briefPath); err != nil {
		t.Fatalf("start terminal: %v: %s", err, data)
	}
	t.Cleanup(func() { _, _ = run("kill-server") })
	var frame string
	eventuallyDetail(t, "the delivered base note appears", func() string { return "\n" + frame }, func() bool {
		data, err := run("capture-pane", "-p", "-t", "proof")
		frame = data
		return err == nil && strings.Contains(frame, "Fetch of origin/main failed") && strings.Contains(strings.Join(strings.Fields(frame), ""), tip)
	})
	if err := os.WriteFile(output, []byte(frame), 0600); err != nil {
		t.Fatal(err)
	}
}
