package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// cleanupRemoteRepo makes a repository that pushes to a bare origin, plus a
// second clone used to change the origin's default branch.
func cleanupRemoteRepo(t *testing.T, name string) (repo, bare, peer string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bare = filepath.Join(base, "origin.git")
	gitIn(t, base, "init", "-q", "--bare", "-b", "main", bare)
	repo = filepath.Join(base, name)
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# "+name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", "README.md")
	gitIn(t, repo, "commit", "-q", "-m", "first")
	gitIn(t, repo, "remote", "add", "origin", bare)
	gitIn(t, repo, "push", "-q", "-u", "origin", "main")
	peer = filepath.Join(base, "peer")
	gitIn(t, base, "clone", "-q", bare, peer)
	return repo, bare, peer
}

// cleanupAddWorktree adds an agent-net worker worktree and returns its folder.
func cleanupAddWorktree(t *testing.T, repo, state, id string) string {
	t.Helper()
	dir := filepath.Join(state, "worktrees", id)
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "worktree", "add", "-q", "-b", "agent-net/"+id, dir)
	return dir
}

// cleanupCommit writes a file in dir and commits it, returning the commit.
func cleanupCommit(t *testing.T, dir, name, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "add", name)
	gitIn(t, dir, "commit", "-q", "-m", content)
	return gitHead(t, dir, "HEAD")
}

// cleanupCandidate is an ended worker worktree with no delivery change, the
// case of a project that does not use the delivery pipeline.
func cleanupCandidate(id, repo, dir string) cleanupWorktree {
	return cleanupWorktree{ID: id, Project: repo, Path: dir, Branch: "agent-net/" + id,
		EndedAt: time.Now()}
}

func cleanupKept(t *testing.T, dir, branch, repo string) {
	t.Helper()
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("worktree removed: %v", err)
	}
	if _, err := gitOut(context.Background(), repo, "show-ref", "--verify", "refs/heads/"+branch); err != nil {
		t.Fatalf("branch removed: %v", err)
	}
}

func cleanupGone(t *testing.T, dir, branch, repo string) {
	t.Helper()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("worktree remains: %v", err)
	}
	if _, err := gitOut(context.Background(), repo, "show-ref", "--verify", "refs/heads/"+branch); err != nil {
		t.Fatalf("branch removed: %s", branch)
	}
}
