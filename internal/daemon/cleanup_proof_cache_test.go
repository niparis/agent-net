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
// count the forks in a delivery reconciliation check.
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

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls.reset(t)
	if got := cleanupSquashCommit(ctx, repo, head, "refs/heads/main"); got != "" {
		t.Fatalf("canceled check found %q", got)
	}
	if got := calls.count(t, "merge-tree --write-tree"); got != 0 {
		t.Fatalf("%d merge-tree calls with a canceled context: %v", got, calls.lines(t))
	}

}
