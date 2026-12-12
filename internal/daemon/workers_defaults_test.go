package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// The defaults of a short request (decision 0002, W17): a repository gets a
// worktree, "none" opts out, and the notice ends with agent-net's checklist.
func TestWorkerDefaultsToAWorktreeInARepository(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)

	res, err := w.startDefault(protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "FAKE:edit FAKE:handback add work.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Worktree == "" || res.Branch == "" || res.Worktree == repo {
		t.Fatalf("no worktree by default: %+v", res)
	}
	if rec := readFake(t, res.Worktree); rec.Cwd != res.Worktree {
		t.Errorf("the worker runs in %s, not in the worktree %s", rec.Cwd, res.Worktree)
	}
	n := w.waitNotice(t, 1)[0]
	if strings.Contains(n.Body, "agent_learn") || strings.Contains(n.Body, protocol.FrictionReportLine) {
		t.Errorf("the notice keeps a line a caller does not act on:\n%s", n.Body)
	}
	if !strings.Contains(n.Body, protocol.ChecklistMarker) || !strings.Contains(n.Body, "read the diff in "+res.Worktree) ||
		!strings.Contains(n.Body, "Merge only if your user asked.") {
		t.Errorf("the notice has no checklist:\n%s", n.Body)
	}
}

// repoWithUnbornHead makes a repository whose HEAD is an unborn master, with a
// branch main that holds a commit. git leaves this after init plus a fetch, and
// the folder is still a real repository.
func repoWithUnbornHead(t *testing.T, name string) string {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seed := filepath.Join(base, name+"-seed")
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, seed, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("# "+name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, seed, "add", "README.md")
	gitIn(t, seed, "commit", "-q", "-m", "first")
	repo := filepath.Join(base, name)
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "init", "-q", "-b", "master")
	gitIn(t, repo, "fetch", "-q", seed, "main:main")
	return repo
}

// A repository whose HEAD is unborn is still a repository. A base branch that
// exists must give a worktree, never the "a base branch needs worktree
// isolation" refusal.
func TestWorkerBaseOnUnbornHeadGetsAWorktree(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := repoWithUnbornHead(t, "shop")
	w.register(t, repo)

	res, err := w.startDefault(protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x", Base: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Worktree == "" || res.Worktree == repo || res.Branch == "" {
		t.Fatalf("no worktree from the base branch: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(res.Worktree, "README.md")); err != nil {
		t.Fatalf("the worktree is not made from main: %v", err)
	}
	if rec := readFake(t, res.Worktree); rec.Cwd != res.Worktree {
		t.Errorf("the worker runs in %s, not in the worktree %s", rec.Cwd, res.Worktree)
	}
}

// Without a base there is no commit to branch from when HEAD is unborn. The
// start must say how to fix it, and must never fall back to the owner's folder.
func TestWorkerWithoutBaseOnUnbornHeadRefusesTheOwnersCheckout(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := repoWithUnbornHead(t, "shop")
	w.register(t, repo)

	_, err := w.startDefault(protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"})
	if err == nil || !strings.Contains(err.Error(), "no commit on HEAD") || !strings.Contains(err.Error(), "pass a base branch") {
		t.Fatalf("start without a base: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(repo, "fake-opencode.json")); statErr == nil {
		t.Error("the worker ran in the owner's checkout")
	}
}

func TestWorkerSandboxFollowsTheNodesMaturity(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	st := g.gw.Store()
	if err := st.SetCharter("shop", "maturity", "mature", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetNodeSetting("shop", protocol.SettingWorkerSandbox, protocol.WorkersSandboxed, "owner"); err != nil {
		t.Fatal(err)
	}
	res := w.mustStart(t, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"})
	if res.Permissions != protocol.WorkersSandboxed {
		t.Fatalf("the worker got %q, want the node's setting %q", res.Permissions, protocol.WorkersSandboxed)
	}
}

func TestWorkerIsolationNoneWorksInTheProjectFolder(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	res := w.mustStart(t, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x", Isolation: protocol.IsolationNone})
	if res.Worktree != "" || res.Branch != "" {
		t.Errorf("a worktree although isolation is none: %+v", res)
	}
	if rec := readFake(t, repo); rec.Cwd != repo {
		t.Errorf("the worker runs in %s, not in the project %s", rec.Cwd, repo)
	}
	// Pi has no permission prompts: it still needs a worktree.
	_, err := w.start(protocol.WorkerStartRequest{Model: "openai/gpt-4.1-nano", Project: "shop", Harness: "pi", Task: "x"})
	if err == nil || !strings.Contains(err.Error(), "needs isolation") {
		t.Errorf("pi with isolation none: %v", err)
	}
	_, err = w.start(protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x", Isolation: "docker"})
	if err == nil || !strings.Contains(err.Error(), `"none"`) {
		t.Errorf("bad isolation: %v", err)
	}
}

// A folder that is not a repository gets no worktree, and no error.
func TestIsGitRepo(t *testing.T) {
	ctx := context.Background()
	if isGitRepo(ctx, t.TempDir()) || isGitWorktree(ctx, t.TempDir()) {
		t.Error("an empty folder is not a repository")
	}
	if !isGitRepo(ctx, newRepo(t, "shop")) {
		t.Error("a repository with a commit is one")
	}
	if isGitRepo(ctx, filepath.Join(os.TempDir(), "agent-net-no-such-folder")) {
		t.Error("a missing folder is not a repository")
	}
	unborn := repoWithUnbornHead(t, "unborn")
	if isGitRepo(ctx, unborn) {
		t.Error("a repository with an unborn HEAD has no commit")
	}
	if !isGitWorktree(ctx, unborn) {
		t.Error("a repository with an unborn HEAD is still a work tree")
	}
}

// A loose model name is resolved on the gateway against the machine's list,
// and the result says how. The provider is subscription-backed (openai maps to
// the Codex quota), because a loose name never resolves to a pay-per-use one.
func TestWorkerModelIsResolved(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNodeWithDetect(t, g, shortSet, inventoryWithModels("opencode", []string{"openai/m1", "openai/m2"}), nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)

	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "M2", Task: "x"})
	if res.Model != "openai/m2" || !strings.HasPrefix(res.ModelNote, "difficulty") || !strings.HasSuffix(res.ModelNote, "M2 -> openai/m2") {
		t.Errorf("resolved model: %q, note %q", res.Model, res.ModelNote)
	}
	rec := readFake(t, repo)
	if m, _ := rec.SessionBody["model"].(map[string]any); m["providerID"] != "openai" || m["id"] != "m2" {
		t.Errorf("the harness got model %v", rec.SessionBody["model"])
	}
	// An exact name needs no note.
	res = w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "openai/m1", Task: "x"})
	if res.Model != "openai/m1" || !strings.HasPrefix(res.ModelNote, "difficulty") || strings.Contains(res.ModelNote, "->") {
		t.Errorf("exact model: %q, note %q", res.Model, res.ModelNote)
	}
	// Two models match equally well: an error that lists them.
	_, err := w.start(protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "openai", Task: "x"})
	if err == nil || !strings.Contains(err.Error(), "openai/m1, openai/m2") {
		t.Errorf("tie: %v", err)
	}
	// Claude has no list: the alias passes through. The fake harness still
	// fails to run, but no stored-list refusal happens before the launch.
	if _, err := w.start(protocol.WorkerStartRequest{Project: "shop", Harness: "claude", Model: "sonnet", Task: "x"}); err != nil &&
		strings.Contains(err.Error(), "no claude model matches") {
		t.Errorf("claude alias: %v", err)
	}
}

// With no project, the worker starts in the project of the calling session. The
// command line has none and must name one.
func TestWorkerProjectDefaultsToTheCallers(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)

	_, err := w.start(protocol.WorkerStartRequest{Model: "fake/m1", Harness: "opencode", Task: "x"})
	if err == nil || !strings.Contains(err.Error(), "no project") {
		t.Errorf("command line without a project: %v", err)
	}
	// An agent session that runs in the repository.
	pi, piID := helloPi(t, w.node, "caller-pi", repo, true)
	res := mustWorker(t, pi.mustCall("worker_start", protocol.WorkerStartRequest{Model: "fake/m1", Harness: "opencode", Task: "x"}))
	if res.Project != "shop" || res.Path != repo || res.Worktree == "" || res.Status != "starting" {
		t.Errorf("worker for the caller's project: %+v", res)
	}
	eventually(t, "the caller's task reaches the worker", func() bool {
		for _, m := range w.messagesOf(t, piID) {
			if m.From == piID && m.To == res.SessionID && m.Type == protocol.TypeRequest {
				return true
			}
		}
		return false
	})
	// A caller in a folder that is not a repository: its folder is a seen
	// project, and the worker gets no worktree there.
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	other, _ := helloPi(t, w.node, "plain-pi", dir, true)
	res = mustWorker(t, other.mustCall("worker_start", protocol.WorkerStartRequest{Model: "fake/m1", Harness: "opencode", Task: "x"}))
	if res.Path != dir || res.Worktree != "" {
		t.Errorf("worker in a plain folder: %+v", res)
	}
}

// When the caller's project is on two machines and neither has a fresh load
// report, the old rule still applies: the caller's own machine wins, and else
// the one that has the harness. A named project also chooses a machine. With
// fresh reports the room rule decides (decision 0018, amended).
func TestWorkerCallerProjectPicksTheMachine(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	a := startWorkerNode(t, g, shortSet, nil)
	b := startWorkerNode(t, g, shortSet, nil)
	ra, rb := newRepo(t, "shop"), newRepo(t, "shop")
	a.register(t, ra)
	b.register(t, rb)
	owner := a.ownerID()
	call := func(from *workerNode, callerProject bool) (res protocol.WorkerStartAnswer, err error) {
		data, err := from.d.call(context.Background(), "worker.start", protocol.WorkerStartFrame{
			WorkerStartRequest: protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x", Isolation: protocol.IsolationNone},
			Owner:              owner, CallerProject: callerProject})
		if err == nil {
			err = json.Unmarshal(data, &res)
		}
		return res, err
	}
	res, err := call(a, true)
	if err != nil || res.NodeID != a.d.NodeID() {
		t.Fatalf("the caller's machine should win: %+v, %v", res, err)
	}
	if res, err := call(a, false); err != nil || res.NodeID == "" {
		t.Errorf("a named project on two machines: %+v, %v", res, err)
	}
}
