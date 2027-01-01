package daemon

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// baseTestRepo makes a project whose branch main tracks origin/main, where
// origin is a local bare repo. It returns the project, the bare repo and a
// second clone that stands in for "work landed by PR on the remote".
func baseTestRepo(t *testing.T) (repo, bare, other string) {
	t.Helper()
	repo = newRepo(t, "base-project")
	root := filepath.Dir(repo)
	bare = filepath.Join(root, "origin.git")
	gitIn(t, root, "init", "-q", "--bare", "-b", "main", bare)
	gitIn(t, repo, "remote", "add", "origin", bare)
	gitIn(t, repo, "push", "-q", "-u", "origin", "main")
	other = filepath.Join(root, "other")
	gitIn(t, root, "clone", "-q", bare, other)
	return repo, bare, other
}

func baseTestCommit(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "add", name)
	gitIn(t, dir, "commit", "-q", "-m", name)
	out, err := gitOut(context.Background(), dir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func baseTestWorker(t *testing.T, repo string) (*Daemon, *worker, *bytes.Buffer) {
	t.Helper()
	var logs bytes.Buffer
	d := &Daemon{cfg: Config{StateDir: t.TempDir()}, log: log.New(&logs, "", 0)}
	w := &worker{id: protocol.NewID("w"), harness: "codex", project: "base-project", path: repo}
	return d, w, &logs
}

func baseTestHead(t *testing.T, dir string) string {
	t.Helper()
	out, err := gitOut(context.Background(), dir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestWorktreeBaseStartsAtUpstreamTip(t *testing.T) {
	repo, _, other := baseTestRepo(t)
	localBefore := baseTestHead(t, repo)
	tip := baseTestCommit(t, other, "landed-by-pr.txt")
	gitIn(t, other, "push", "-q", "origin", "main")

	d, w, _ := baseTestWorker(t, repo)
	if err := d.createWorktree(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	if got := baseTestHead(t, w.worktree); got != tip {
		t.Fatalf("worktree starts at %s, want origin tip %s", got, tip)
	}
	if w.base != tip {
		t.Fatalf("worker base %s, want %s", w.base, tip)
	}
	// The owner's checkout is untouched.
	if got := baseTestHead(t, repo); got != localBefore {
		t.Fatalf("local main moved to %s, was %s", got, localBefore)
	}
	if _, err := os.Stat(filepath.Join(repo, "landed-by-pr.txt")); err == nil {
		t.Fatal("the owner's checkout was changed")
	}
}

// The owner's commits on the default branch that origin lacks reach the worker,
// because the checkout is that branch and strictly ahead of origin.
func TestWorktreeBaseUnpushedCommitKeepsLocalHead(t *testing.T) {
	repo, _, _ := baseTestRepo(t)
	local := baseTestCommit(t, repo, "unpushed.txt")

	d, w, logs := baseTestWorker(t, repo)
	if err := d.createWorktree(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	if got := baseTestHead(t, w.worktree); got != local {
		t.Fatalf("worktree starts at %s, want local head %s", got, local)
	}
	if w.base != local {
		t.Fatalf("worker base %s, want %s", w.base, local)
	}
	if !strings.Contains(logs.String(), "worktree base") {
		t.Fatalf("no log line that says why: %q", logs.String())
	}
}

func TestWorktreeBaseNoUpstreamKeepsLocalHead(t *testing.T) {
	repo := newRepo(t, "base-project")
	local := baseTestHead(t, repo)

	d, w, logs := baseTestWorker(t, repo)
	if err := d.createWorktree(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	if got := baseTestHead(t, w.worktree); got != local || w.base != local {
		t.Fatalf("worktree starts at %s, base %s, want %s", got, w.base, local)
	}
	if !strings.Contains(logs.String(), "worktree base") {
		t.Fatalf("no log line that says why: %q", logs.String())
	}
}

func TestWorktreeBaseFetchFailureKeepsLocalHead(t *testing.T) {
	repo, bare, _ := baseTestRepo(t)
	local := baseTestHead(t, repo)
	if err := os.RemoveAll(bare); err != nil {
		t.Fatal(err)
	}

	d, w, logs := baseTestWorker(t, repo)
	if err := d.createWorktree(context.Background(), w); err != nil {
		t.Fatalf("the worker must still start: %v", err)
	}
	if got := baseTestHead(t, w.worktree); got != local || w.base != local {
		t.Fatalf("worktree starts at %s, base %s, want %s", got, w.base, local)
	}
	if !strings.Contains(logs.String(), "worktree base") {
		t.Fatalf("no log line that says why: %q", logs.String())
	}
}

// A base that names a branch other than the default one is the local branch,
// even when origin's default branch has moved on.
func TestWorktreeBaseRequestedBaseIgnoresUpstream(t *testing.T) {
	repo, _, other := baseTestRepo(t)
	gitIn(t, repo, "checkout", "-q", "-b", "topic")
	local := baseTestCommit(t, repo, "topic.txt")
	gitIn(t, repo, "checkout", "-q", "main")
	baseTestCommit(t, other, "remote.txt")
	gitIn(t, other, "push", "-q", "origin", "main")

	d, w, _ := baseTestWorker(t, repo)
	if err := d.createWorktree(context.Background(), w, "topic"); err != nil {
		t.Fatal(err)
	}
	if got := baseTestHead(t, w.worktree); got != local {
		t.Fatalf("a requested base must stay local: got %s want %s", got, local)
	}
}

func TestWorktreeBaseFallsBackToOrigin(t *testing.T) {
	for _, tc := range []struct {
		name    string
		tracked bool
		local   bool
	}{
		{name: "campaign/tracked", tracked: true},
		{name: "campaign/untracked"},
		{name: "topic"},
		{name: "campaign/local", tracked: true, local: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _, other := baseTestRepo(t)
			if tc.tracked {
				gitIn(t, other, "push", "-q", "origin", "HEAD:refs/heads/"+tc.name)
				gitIn(t, repo, "fetch", "-q", "origin")
			}
			want := baseTestCommit(t, other, "remote-tip.txt")
			gitIn(t, other, "push", "-q", "origin", "HEAD:refs/heads/"+tc.name)
			if tc.local {
				gitIn(t, repo, "branch", tc.name)
				want = baseTestHead(t, repo)
			}

			d, w, _ := baseTestWorker(t, repo)
			if err := d.createWorktree(t.Context(), w, tc.name); err != nil {
				t.Fatal(err)
			}
			if got := baseTestHead(t, w.worktree); got != want || w.base != want {
				t.Fatalf("worktree head %s, worker base %s, want %s", got, w.base, want)
			}
		})
	}
}

func TestWorktreeBaseMissingLocallyAndOnOrigin(t *testing.T) {
	repo, _, _ := baseTestRepo(t)
	d, w, _ := baseTestWorker(t, repo)
	err := d.createWorktree(t.Context(), w, "campaign/missing")
	if err == nil || !strings.Contains(err.Error(), `base branch "campaign/missing" does not exist locally or on origin`) {
		t.Fatalf("createWorktree error = %v, want both lookup locations", err)
	}
}

func TestWorktreeBaseRequestedRemoteBranchFetchesFreshTip(t *testing.T) {
	repo, _, other := baseTestRepo(t)
	tip := baseTestCommit(t, other, "landed-by-pr.txt")
	gitIn(t, other, "push", "-q", "origin", "main")

	d, w, _ := baseTestWorker(t, repo)
	if err := d.createWorktree(context.Background(), w, "origin/main"); err != nil {
		t.Fatal(err)
	}
	if got := baseTestHead(t, w.worktree); got != tip || w.base != tip {
		t.Fatalf("worktree starts at %s, base %s, want freshly fetched origin/main %s", got, w.base, tip)
	}
}

func TestWorktreeBaseLocalBranchWinsOverRemoteBranch(t *testing.T) {
	repo, _, other := baseTestRepo(t)
	gitIn(t, repo, "checkout", "-q", "-b", "origin/main")
	local := baseTestCommit(t, repo, "local-origin-main.txt")
	tip := baseTestCommit(t, other, "remote-main.txt")
	gitIn(t, other, "push", "-q", "origin", "main")

	d, w, _ := baseTestWorker(t, repo)
	if err := d.createWorktree(context.Background(), w, "origin/main"); err != nil {
		t.Fatal(err)
	}
	if got := baseTestHead(t, w.worktree); got != local || w.base != local {
		t.Fatalf("worktree starts at %s, base %s, want local branch %s (remote is %s)", got, w.base, local, tip)
	}
}

// baseTestKilledFetch puts a git first on PATH whose fetch kills itself with
// SIGKILL, the way a fetch cut short by a timeout under load ends. Every other
// git call runs the real git.
func baseTestKilledFetch(t *testing.T) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	// gitWithInput runs "-C <dir> <subcommand> ...", so the subcommand is $3.
	script := "#!/bin/sh\n" +
		"if [ \"$3\" = fetch ]; then kill -KILL $$; fi\n" +
		"exec " + realGit + " \"$@\"\n"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// The fetch is killed, but origin/main is known locally, so the start goes on
// from that ref. The remote is ahead, so a fetch that worked would start later.
func TestWorktreeBaseKilledFetchStartsFromLocalRemoteRef(t *testing.T) {
	repo, _, other := baseTestRepo(t)
	baseTestCommit(t, other, "landed-by-pr.txt")
	gitIn(t, other, "push", "-q", "origin", "main")
	local := baseTestHead(t, repo)
	baseTestKilledFetch(t)

	d, w, logs := baseTestWorker(t, repo)
	if err := d.createWorktree(context.Background(), w, "origin/main"); err != nil {
		t.Fatal(err)
	}
	if got := baseTestHead(t, w.worktree); got != local || w.base != local {
		t.Fatalf("worktree starts at %s, base %s, want local origin/main %s", got, w.base, local)
	}
	if !strings.Contains(logs.String(), "starting from local origin/main") {
		t.Fatalf("log does not say the start used the local ref: %q", logs.String())
	}
}

// With no local origin/main, a failed fetch is not a missing branch: git did not
// say the ref is missing. The error names the fetch and git's reason.
func TestWorktreeBaseFailedFetchWithoutLocalRefSaysFetchFailed(t *testing.T) {
	repo, _, _ := baseTestRepo(t)
	gitIn(t, repo, "update-ref", "-d", "refs/remotes/origin/main")
	baseTestKilledFetch(t)

	d, w, _ := baseTestWorker(t, repo)
	err := d.createWorktree(context.Background(), w, "origin/main")
	if err == nil {
		t.Fatal("createWorktree succeeded, want a fetch error")
	}
	msg := err.Error()
	if strings.Contains(msg, "does not exist") || !strings.Contains(msg, "fetch of origin/main failed") || !strings.Contains(msg, "signal: killed") {
		t.Fatalf("error %q, want it to say the fetch of origin/main failed and why", msg)
	}
}

// A base branch that cannot be fetched has nothing to do with the model, so
// its start error gets no live model lookup.
func TestStartFailureForBaseBranchHasNoModelLookup(t *testing.T) {
	base := &baseBranchError{name: "origin/main", err: errors.New("fetch of origin/main failed")}
	err := (&Daemon{}).explainStartFailure(context.Background(), "claude", "claude-sonnet-5-5", base)
	if err != base {
		t.Fatalf("error %q, want the base branch error unchanged", err)
	}
}

func TestWorktreeBaseUnknownBranchKeepsClearError(t *testing.T) {
	repo, _, _ := baseTestRepo(t)
	d, w, _ := baseTestWorker(t, repo)
	err := d.createWorktree(context.Background(), w, "origin/does-not-exist")
	if err == nil || !strings.Contains(err.Error(), `base branch "origin/does-not-exist" does not exist`) {
		t.Fatalf("unknown base error = %v, want clear missing-base error", err)
	}
}

// Naming the default branch as the base gives the same start as no base: the
// fetched origin tip. A local main that is behind lacks the day's merged commits.
func TestWorktreeBaseRequestedDefaultBranchStartsAtUpstreamTip(t *testing.T) {
	repo, _, other := baseTestRepo(t)
	localBefore := baseTestHead(t, repo)
	tip := baseTestCommit(t, other, "landed-by-pr.txt")
	gitIn(t, other, "push", "-q", "origin", "main")

	d, w, logs := baseTestWorker(t, repo)
	if err := d.createWorktree(context.Background(), w, "main"); err != nil {
		t.Fatal(err)
	}
	if got := baseTestHead(t, w.worktree); got != tip {
		t.Fatalf("worktree starts at %s, want origin tip %s", got, tip)
	}
	if w.base != tip {
		t.Fatalf("worker base %s, want %s", w.base, tip)
	}
	if !strings.Contains(logs.String(), "starting from origin/main") {
		t.Fatalf("no log line that says where the worker starts: %q", logs.String())
	}
	if got := baseTestHead(t, repo); got != localBefore {
		t.Fatalf("local main moved to %s, was %s", got, localBefore)
	}
}

// A named default branch with unpushed commits reaches the worker even when the
// checkout is on another branch, and the default branch is looked up once.
func TestWorktreeBaseRequestedDefaultBranchKeepsUnpushedCommit(t *testing.T) {
	repo, _, _ := baseTestRepo(t)
	local := baseTestCommit(t, repo, "unpushed.txt")
	gitIn(t, repo, "checkout", "-q", "-b", "topic")
	baseTestCommit(t, repo, "topic.txt")
	calls := recordGitCalls(t)

	d, w, _ := baseTestWorker(t, repo)
	if err := d.createWorktree(context.Background(), w, "main"); err != nil {
		t.Fatal(err)
	}
	if got := baseTestHead(t, w.worktree); got != local || w.base != local {
		t.Fatalf("worktree starts at %s, base %s, want the unpushed main %s", got, w.base, local)
	}
	if n := strings.Count(calls(), "symbolic-ref -q refs/remotes/origin/HEAD"); n != 1 {
		t.Fatalf("the default branch was looked up %d times, want 1", n)
	}
}

// recordGitCalls puts a git that logs its arguments first on PATH and returns
// what it logged so far.
func recordGitCalls(t *testing.T) func() string {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	logFile := filepath.Join(dir, "calls")
	script := "#!/bin/sh\necho \"$*\" >> '" + logFile + "'\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() string {
		out, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
}

// The brief lint reads the same base tree as the worktree, so a named default
// branch must show the files that landed on origin.
func TestWorkerBriefRepoRequestedDefaultBranchReadsUpstreamTip(t *testing.T) {
	repo, _, other := baseTestRepo(t)
	baseTestCommit(t, other, "landed-by-pr.txt")
	gitIn(t, other, "push", "-q", "origin", "main")

	d, _, _ := baseTestWorker(t, repo)
	brief, err := d.workerBriefRepo(context.Background(), protocol.WorkerBriefRepoRequest{Path: repo, Base: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(brief.Files, "landed-by-pr.txt") {
		t.Fatalf("brief repo files %v miss the file that landed on origin", brief.Files)
	}
}

// A worker starts from origin's default branch even when the owner's checkout
// is on another branch: an upgrade or a merge lands on the remote, and the
// local branch the owner left checked out stays behind.
func TestWorktreeBaseStartsAtOriginDefaultBranch(t *testing.T) {
	repo, _, other := baseTestRepo(t)
	gitIn(t, repo, "checkout", "-q", "-b", "topic")
	gitIn(t, repo, "push", "-q", "-u", "origin", "topic")
	gitIn(t, repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	tip := baseTestCommit(t, other, "landed-by-pr.txt")
	gitIn(t, other, "push", "-q", "origin", "main")

	d, w, _ := baseTestWorker(t, repo)
	if err := d.createWorktree(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	if got := baseTestHead(t, w.worktree); got != tip {
		t.Fatalf("worktree starts at %s, want origin/main tip %s", got, tip)
	}
	if w.base != tip {
		t.Fatalf("worker base %s, want %s", w.base, tip)
	}
}

// A checkout on a side branch with its own commit must not hold the worker
// back: the worker starts from origin's default branch.
func TestWorktreeBaseSideBranchStartsAtOriginDefault(t *testing.T) {
	repo, _, other := baseTestRepo(t)
	gitIn(t, repo, "checkout", "-q", "-b", "side")
	baseTestCommit(t, repo, "side-work.txt")
	tip := baseTestCommit(t, other, "landed-by-pr.txt")
	gitIn(t, other, "push", "-q", "origin", "main")

	d, w, logs := baseTestWorker(t, repo)
	if err := d.createWorktree(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	if got := baseTestHead(t, w.worktree); got != tip || w.base != tip {
		t.Fatalf("worktree starts at %s, base %s, want origin/main tip %s", got, w.base, tip)
	}
	if !strings.Contains(logs.String(), "on branch side") {
		t.Fatalf("the log does not say why the local head was left out: %q", logs.String())
	}
}

// A local main with a commit origin lacks, while origin has moved on, is
// diverged. The worker starts from origin's default branch.
func TestWorktreeBaseDivergedMainStartsAtOriginDefault(t *testing.T) {
	repo, _, other := baseTestRepo(t)
	baseTestCommit(t, repo, "unpushed.txt")
	tip := baseTestCommit(t, other, "landed-by-pr.txt")
	gitIn(t, other, "push", "-q", "origin", "main")

	d, w, logs := baseTestWorker(t, repo)
	if err := d.createWorktree(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	if got := baseTestHead(t, w.worktree); got != tip || w.base != tip {
		t.Fatalf("worktree starts at %s, base %s, want origin/main tip %s", got, w.base, tip)
	}
	if !strings.Contains(logs.String(), "diverged") {
		t.Fatalf("the log does not say why the local head was left out: %q", logs.String())
	}
}

// A detached checkout is not the default branch, so it does not keep its
// unpushed commit as the base either.
func TestWorktreeBaseDetachedHeadStartsAtOriginDefault(t *testing.T) {
	repo, _, other := baseTestRepo(t)
	gitIn(t, repo, "checkout", "-q", "--detach")
	baseTestCommit(t, repo, "detached-work.txt")
	tip := baseTestCommit(t, other, "landed-by-pr.txt")
	gitIn(t, other, "push", "-q", "origin", "main")

	d, w, _ := baseTestWorker(t, repo)
	if err := d.createWorktree(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	if got := baseTestHead(t, w.worktree); got != tip || w.base != tip {
		t.Fatalf("worktree starts at %s, base %s, want origin/main tip %s", got, w.base, tip)
	}
}

// A config.lock that git left behind must not stop worktree creation or the
// branch upstream write. An empty lock older than ten seconds is stale; a
// fresh one or one that holds content belongs to a running process.
func TestWorktreeStaleConfigLockRemoved(t *testing.T) {
	writeLock := func(t *testing.T, repo, content string, age time.Duration) string {
		t.Helper()
		path := filepath.Join(repo, ".git", "config.lock")
		if err := os.WriteFile(path, []byte(content), 0o444); err != nil {
			t.Fatal(err)
		}
		stamp := time.Now().Add(-age)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		return path
	}

	t.Run("stale empty lock is removed", func(t *testing.T) {
		repo, _, _ := baseTestRepo(t)
		lock := writeLock(t, repo, "", time.Minute)

		d, w, logs := baseTestWorker(t, repo)
		if err := d.createWorktree(context.Background(), w); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(lock); !os.IsNotExist(err) {
			t.Fatalf("stale lock still there: %v", err)
		}
		if !strings.Contains(logs.String(), "worker.git stale config.lock removed path="+lock) {
			t.Fatalf("no removal log line: %q", logs.String())
		}
		// The upstream write needs the config lock, so this proves it went through.
		out, err := gitOut(context.Background(), repo, "config", "--get", "branch."+w.branch+".remote")
		if err != nil || out != "origin" {
			t.Fatalf("branch upstream is %q (%v), want origin", out, err)
		}
	})

	for _, tc := range []struct {
		name    string
		content string
		age     time.Duration
	}{
		{"fresh lock is kept", "", 0},
		{"old lock with content is kept", "pid 123", time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _, _ := baseTestRepo(t)
			lock := writeLock(t, repo, tc.content, tc.age)

			d, w, logs := baseTestWorker(t, repo)
			if err := d.createWorktree(context.Background(), w); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(lock); err != nil {
				t.Fatalf("lock was removed: %v", err)
			}
			if strings.Contains(logs.String(), "stale config.lock removed") {
				t.Fatalf("log claims a removal: %q", logs.String())
			}
		})
	}
}

func TestWorktreeBaseFailedFetchUsesNewerRemote(t *testing.T) {
	repo, bare, other := baseTestRepo(t)
	tip := baseTestCommit(t, other, "newer.txt")
	gitIn(t, other, "push", "-q", "origin", "main")
	gitIn(t, repo, "fetch", "-q", "origin")
	if err := os.RemoveAll(bare); err != nil {
		t.Fatal(err)
	}
	d, w, _ := baseTestWorker(t, repo)
	if err := d.createWorktree(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	if got := baseTestHead(t, w.worktree); got != tip {
		t.Fatalf("base = %s, want remote %s", got, tip)
	}
	if !strings.Contains(w.baseNote, tip) || !strings.Contains(strings.ToLower(w.baseNote), "fetch") {
		t.Fatalf("base note = %q", w.baseNote)
	}
}

func baseTestBlockedFetch(t *testing.T) (string, string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	fifo, calls := filepath.Join(dir, "gate"), filepath.Join(dir, "calls")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nif [ \"$3\" = fetch ]; then\n echo fetch >> '" + calls + "'\n read line < '" + fifo + "'\nfi\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return fifo, calls
}

func TestConcurrentWorktreeStartsShareFetch(t *testing.T) {
	repo, _, _ := baseTestRepo(t)
	fifo, calls := baseTestBlockedFetch(t)
	d, first, _ := baseTestWorker(t, repo)
	second := &worker{id: protocol.NewID("w"), harness: "codex", project: "base-project", path: repo}
	joined := make(chan struct{}, 2)
	d.cfg.testFetchJoined = func() { joined <- struct{}{} }
	results := make(chan error, 2)
	go func() { results <- d.createWorktree(context.Background(), first) }()
	<-joined
	go func() { results <- d.createWorktree(context.Background(), second) }()
	<-joined
	gate, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = gate.WriteString("go\n")
	if err != nil {
		t.Fatal(err)
	}
	gate.Close()
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(data), "fetch\n"); got != 1 {
		t.Fatalf("fetches = %d, want 1", got)
	}
}

func TestWorktreeBaseKilledFetchUsesNewerRemote(t *testing.T) {
	repo, _, other := baseTestRepo(t)
	tip := baseTestCommit(t, other, "landed.txt")
	gitIn(t, other, "push", "-q", "origin", "main")
	gitIn(t, repo, "fetch", "-q", "origin")
	baseTestKilledFetch(t)
	d, w, _ := baseTestWorker(t, repo)
	if err := d.createWorktree(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	if got := baseTestHead(t, w.worktree); got != tip || !strings.Contains(w.baseNote, tip) || !strings.Contains(w.baseNote, "failed") {
		t.Fatalf("base %s, note %q, want %s and a failure", got, w.baseNote, tip)
	}
}

func TestWorktreeBaseTimedOutFetchUsesNewerRemote(t *testing.T) {
	repo, _, other := baseTestRepo(t)
	tip := baseTestCommit(t, other, "landed.txt")
	gitIn(t, other, "push", "-q", "origin", "main")
	gitIn(t, repo, "fetch", "-q", "origin")
	fifo, _ := baseTestBlockedFetch(t)
	d, w, _ := baseTestWorker(t, repo)
	joined := make(chan struct{}, 1)
	d.cfg.testFetchJoined = func() { joined <- struct{}{} }
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- d.createWorktree(ctx, w) }()
	<-joined
	err := <-result
	drained := d.workerFetches.DoChan(resolved(filepath.Join(repo, ".git"))+"\x00main", func() (any, error) { return nil, errors.New("fetch already ended") })
	gate, gateErr := os.OpenFile(fifo, os.O_WRONLY, 0)
	if gateErr != nil {
		t.Fatal(gateErr)
	}
	if _, gateErr = gate.WriteString("go\n"); gateErr != nil {
		t.Fatal(gateErr)
	}
	gate.Close()
	if fetch := <-drained; fetch.Err != nil {
		t.Fatal(fetch.Err)
	}
	if err != nil {
		t.Fatal(err)
	}
	if got := baseTestHead(t, w.worktree); got != tip || !strings.Contains(w.baseNote, tip) || !strings.Contains(w.baseNote, "failed") {
		t.Fatalf("base %s, note %q, want %s and a failure", got, w.baseNote, tip)
	}
}
