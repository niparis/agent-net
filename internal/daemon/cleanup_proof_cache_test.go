package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitCalls wraps the real git in a script that logs every command. The tests
// count the forks a cleanup proof makes, which is the cost the cache removes.
// It changes PATH, so a test that uses it must not run in parallel.
type gitCalls struct {
	path string
}

func countGitCalls(t *testing.T) *gitCalls {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$GIT_CALLS\"\nexec \"$GIT_REAL\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CALLS", filepath.Join(dir, "calls.log"))
	t.Setenv("GIT_REAL", realGit)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return &gitCalls{path: filepath.Join(dir, "calls.log")}
}

func (c *gitCalls) reset(t *testing.T) {
	t.Helper()
	if err := os.Remove(c.path); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func (c *gitCalls) lines(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(c.path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// count counts the git commands whose arguments hold sub.
func (c *gitCalls) count(t *testing.T, sub string) int {
	t.Helper()
	n := 0
	for _, line := range c.lines(t) {
		if strings.Contains(line, sub) {
			n++
		}
	}
	return n
}

// cleanupProofCachePass runs one proof the way cleanupProjects does: refresh
// the remote default ref, resolve the two ref commits once, then prepare the
// proof with the daemon's cache.
func cleanupProofCachePass(t *testing.T, d *Daemon, w *cleanupWorktree) {
	t.Helper()
	ctx := context.Background()
	w.DefaultBranch = cleanupDefaultBranch(ctx, w.Project, w.DefaultBranch)
	w.RemoteDefaultRef = cleanupFetchDefault(ctx, w.Project, w.DefaultBranch)
	w.DefaultRefSHA, w.RemoteRefSHA = "", ""
	if w.DefaultBranch != "" {
		w.DefaultRefSHA = cleanupRefSHA(ctx, w.Project, "refs/heads/"+w.DefaultBranch)
	}
	if w.RemoteDefaultRef != "" {
		w.RemoteRefSHA = cleanupRefSHA(ctx, w.Project, w.RemoteDefaultRef)
	}
	w.proofCache = &d.cleanupProofCache
	if err := cleanupPrepareProof(ctx, w); err != nil {
		t.Fatal(err)
	}
}

func cleanupProofCacheEmpty(c *cleanupProofCache) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries) == 0 && len(c.scans) == 0
}

// A branch whose default and remote refs point at one commit is checked once:
// one merge-tree per commit on the ref, and no rev-parse for a tree.
func TestCleanupProofDeduplicatesSameSHARefs(t *testing.T) {
	calls := countGitCalls(t)
	repo, _, _ := cleanupRemoteRepo(t, "project")
	state := t.TempDir()
	dir := cleanupAddWorktree(t, repo, state, "w_dedupe")
	cleanupCommit(t, dir, "branch-one", "branch-one")
	cleanupCommit(t, dir, "branch-two", "branch-two")
	const commits = 3
	for i := 0; i < commits; i++ {
		name := fmt.Sprintf("main-%d", i)
		cleanupCommit(t, repo, name, name)
	}
	gitIn(t, repo, "push", "-q", "origin", "main")

	d := &Daemon{}
	w := cleanupCandidate("w_dedupe", repo, dir)
	calls.reset(t)
	cleanupProofCachePass(t, d, &w)

	if w.DefaultRefSHA != w.RemoteRefSHA {
		t.Fatalf("the refs should point at one commit: %s and %s", w.DefaultRefSHA, w.RemoteRefSHA)
	}
	if got := calls.count(t, "merge-tree --write-tree"); got > commits {
		t.Fatalf("%d merge-tree calls for %d commits; the shared ref commit was checked twice", got, commits)
	}
	if got := calls.count(t, "^{tree}"); got != 0 {
		t.Fatalf("%d rev-parse tree calls, want none: %v", got, calls.lines(t))
	}
	if got := calls.count(t, "merge-base --is-ancestor"); got != 1 {
		t.Fatalf("%d ancestor checks, want one: %v", got, calls.lines(t))
	}
	if got := calls.count(t, "cherry"); got != 1 {
		t.Fatalf("%d cherry calls, want one: %v", got, calls.lines(t))
	}
	if w.MergedReason != "" {
		t.Fatalf("unmerged branch proved merged: %q", w.MergedReason)
	}
}

// A second pass with nothing changed forks no cherry and no merge-tree. A ref
// that moves forward is only asked about its new commits, and a squash merge
// on it is still found.
func TestCleanupProofCacheSkipsRepeatedTicks(t *testing.T) {
	calls := countGitCalls(t)
	repo, _, peer := cleanupRemoteRepo(t, "project")
	state := t.TempDir()
	dir := cleanupAddWorktree(t, repo, state, "w_ticks")
	cleanupCommit(t, dir, "branch-one", "branch-one")
	cleanupCommit(t, dir, "branch-two", "branch-two")
	for i := 0; i < 3; i++ {
		name := fmt.Sprintf("main-%d", i)
		cleanupCommit(t, repo, name, name)
	}
	gitIn(t, repo, "push", "-q", "origin", "main")

	d := &Daemon{}
	w := cleanupCandidate("w_ticks", repo, dir)
	calls.reset(t)
	cleanupProofCachePass(t, d, &w)
	if first := calls.count(t, "merge-tree --write-tree"); first == 0 {
		t.Fatalf("the first pass checked no commit: %v", calls.lines(t))
	}
	if w.MergedReason != "" {
		t.Fatalf("unmerged branch proved merged: %q", w.MergedReason)
	}

	// The same repository, unchanged: every answer comes from the cache.
	w = cleanupCandidate("w_ticks", repo, dir)
	calls.reset(t)
	cleanupProofCachePass(t, d, &w)
	if got := calls.count(t, "merge-tree --write-tree"); got != 0 {
		t.Fatalf("%d merge-tree calls in an unchanged pass, want none: %v", got, calls.lines(t))
	}
	if got := calls.count(t, "cherry"); got != 0 {
		t.Fatalf("%d cherry calls in an unchanged pass, want none: %v", got, calls.lines(t))
	}
	if w.MergedReason != "" {
		t.Fatalf("unmerged branch proved merged: %q", w.MergedReason)
	}

	// One unrelated commit on origin/main: only that commit is checked.
	gitIn(t, peer, "fetch", "-q", "origin", "main")
	gitIn(t, peer, "merge", "-q", "--ff-only", "origin/main")
	cleanupCommit(t, peer, "unrelated", "unrelated")
	gitIn(t, peer, "push", "-q", "origin", "main")

	w = cleanupCandidate("w_ticks", repo, dir)
	calls.reset(t)
	cleanupProofCachePass(t, d, &w)
	if got := calls.count(t, "merge-tree --write-tree"); got != 1 {
		t.Fatalf("%d merge-tree calls after one new commit, want one: %v", got, calls.lines(t))
	}
	if w.MergedReason != "" {
		t.Fatalf("unmerged branch proved merged: %q", w.MergedReason)
	}

	// The branch lands on main as one squash commit. The forward scan sees it.
	gitIn(t, repo, "fetch", "-q", "origin", "main")
	gitIn(t, repo, "merge", "-q", "--ff-only", "origin/main")
	gitIn(t, repo, "merge", "-q", "--squash", "agent-net/w_ticks")
	gitIn(t, repo, "commit", "-q", "-m", "squash")
	gitIn(t, repo, "push", "-q", "origin", "main")

	w = cleanupCandidate("w_ticks", repo, dir)
	cleanupProofCachePass(t, d, &w)
	if w.MergedReason != "merged-squash" {
		t.Fatalf("reason %q, want merged-squash", w.MergedReason)
	}
}

// A branch that conflicts with the default branch is still cached: the
// conflict is an answer about those commits, not a failed check.
func TestCleanupProofCacheCachesConflictResult(t *testing.T) {
	calls := countGitCalls(t)
	repo, _, _ := cleanupRemoteRepo(t, "project")
	state := t.TempDir()
	dir := cleanupAddWorktree(t, repo, state, "w_conflict")
	cleanupCommit(t, dir, "conflict", "branch")
	cleanupCommit(t, dir, "extra", "branch")
	// The default branch adds the same path with other content, then settles
	// on the branch's content. Merging the branch into the first commit
	// conflicts; the later commit is not a squash.
	cleanupCommit(t, repo, "conflict", "main")
	if err := os.WriteFile(filepath.Join(repo, "conflict"), []byte("branch"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", "conflict")
	gitIn(t, repo, "commit", "-q", "-m", "resolve")
	gitIn(t, repo, "push", "-q", "origin", "main")

	d := &Daemon{}
	w := cleanupCandidate("w_conflict", repo, dir)
	calls.reset(t)
	cleanupProofCachePass(t, d, &w)
	if got := calls.count(t, "merge-tree --write-tree"); got == 0 {
		t.Fatalf("the first pass checked no commit: %v", calls.lines(t))
	}
	if w.MergedReason != "" {
		t.Fatalf("unmerged branch proved merged: %q", w.MergedReason)
	}

	// The conflict is cached: a second unchanged pass forks no merge-tree.
	w = cleanupCandidate("w_conflict", repo, dir)
	calls.reset(t)
	cleanupProofCachePass(t, d, &w)
	if got := calls.count(t, "merge-tree --write-tree"); got != 0 {
		t.Fatalf("%d merge-tree calls in an unchanged pass, want none: %v", got, calls.lines(t))
	}

	// A later commit with the squash shape is still found.
	if err := os.WriteFile(filepath.Join(repo, "extra"), []byte("branch"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", "extra")
	gitIn(t, repo, "commit", "-q", "-m", "squash")
	gitIn(t, repo, "push", "-q", "origin", "main")
	w = cleanupCandidate("w_conflict", repo, dir)
	cleanupProofCachePass(t, d, &w)
	if w.MergedReason != "merged-squash" {
		t.Fatalf("reason %q, want merged-squash", w.MergedReason)
	}
}

// A canceled context returns before any git fork and leaves the cache empty.
func TestCleanupSquashCommitStopsOnCanceledContext(t *testing.T) {
	calls := countGitCalls(t)
	repo, _, _ := cleanupRemoteRepo(t, "project")
	state := t.TempDir()
	dir := cleanupAddWorktree(t, repo, state, "w_cancel")
	cleanupCommit(t, dir, "branch-one", "branch-one")
	cleanupCommit(t, dir, "branch-two", "branch-two")
	for i := 0; i < 5; i++ {
		name := fmt.Sprintf("main-%d", i)
		cleanupCommit(t, repo, name, name)
	}
	gitIn(t, repo, "push", "-q", "origin", "main")
	head := gitHead(t, dir, "HEAD")
	mainSHA := gitHead(t, repo, "HEAD")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls.reset(t)
	if got := cleanupSquashCommit(ctx, repo, head, "refs/heads/main"); got != "" {
		t.Fatalf("canceled check found %q", got)
	}
	if got := calls.count(t, "merge-tree --write-tree"); got != 0 {
		t.Fatalf("%d merge-tree calls with a canceled context: %v", got, calls.lines(t))
	}

	d := &Daemon{}
	refs := []cleanupProofRef{{ref: "refs/heads/main", sha: mainSHA}}
	if got := cleanupMergedElsewhereProof(ctx, &d.cleanupProofCache, repo, head, refs); got != "" {
		t.Fatalf("canceled proof found %q", got)
	}
	if !cleanupProofCacheEmpty(&d.cleanupProofCache) {
		t.Fatal("a canceled proof wrote to the cache")
	}
}
