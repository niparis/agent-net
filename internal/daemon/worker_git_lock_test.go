package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runGitTestCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test User",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test User",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestGitTimeoutRemovesRefLock(t *testing.T) {
	cases := []struct {
		name    string
		lockRel string
		setup   func(t *testing.T, local, remote string) []string
	}{
		{
			name:    "fetch",
			lockRel: "refs/remotes/origin/main.lock",
			setup: func(t *testing.T, local, remote string) []string {
				pusher := filepath.Join(t.TempDir(), "pusher")
				runGitTestCmd(t, filepath.Dir(pusher), "clone", remote, pusher)
				runGitTestCmd(t, pusher, "commit", "--allow-empty", "-m", "remote update")
				runGitTestCmd(t, pusher, "push", "origin", "main")
				return []string{"fetch", "--quiet", "--no-tags", "origin", "+refs/heads/main:refs/remotes/origin/main"}
			},
		},
		{
			name:    "push",
			lockRel: "refs/remotes/origin/agent-net/w_test.lock",
			setup: func(t *testing.T, local, remote string) []string {
				runGitTestCmd(t, local, "checkout", "-b", "agent-net/w_test")
				runGitTestCmd(t, local, "commit", "--allow-empty", "-m", "worker commit")
				return []string{"push", "origin", "HEAD:refs/heads/agent-net/w_test"}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			remote := filepath.Join(root, "remote.git")
			runGitTestCmd(t, root, "init", "--bare", "-b", "main", remote)

			seed := filepath.Join(root, "seed")
			runGitTestCmd(t, root, "clone", remote, seed)
			runGitTestCmd(t, seed, "checkout", "-b", "main")
			runGitTestCmd(t, seed, "commit", "--allow-empty", "-m", "init")
			runGitTestCmd(t, seed, "push", "-u", "origin", "main")

			local := filepath.Join(root, "local")
			runGitTestCmd(t, root, "clone", remote, local)

			args := tc.setup(t, local, remote)

			gitDir := filepath.Join(local, ".git")
			lockPath := filepath.Join(gitDir, filepath.FromSlash(tc.lockRel))
			readyFile := filepath.Join(root, tc.name+".ready")

			// The reference-transaction hook runs in the "prepared" phase
			// while git holds the target ref's .lock file on disk.
			hookPath := filepath.Join(gitDir, "hooks", "reference-transaction")
			hookScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "prepared" ]; then
  if [ -e %q ]; then
    printf 'locked' > %q
    exec sleep 2
  fi
fi
`, lockPath, readyFile)
			if err := os.WriteFile(hookPath, []byte(hookScript), 0o755); err != nil {
				t.Fatal(err)
			}

			// Cancel the context once git holds the ref lock, with a safety timeout.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			done := make(chan error, 1)
			go func() {
				_, err := gitOutWithContext(ctx, local, args...)
				done <- err
			}()

			eventually(t, "git holds "+tc.lockRel, func() bool {
				_, err := os.Stat(readyFile)
				return err == nil
			})
			cancel()

			err := <-done
			if err == nil {
				t.Fatalf("git %s succeeded despite cancel while holding %s", tc.name, tc.lockRel)
			}
			if _, statErr := os.Stat(lockPath); statErr == nil {
				t.Fatalf("ref lock left behind after cancel: %s", lockPath)
			} else if !os.IsNotExist(statErr) {
				t.Fatalf("stat %s: %v", lockPath, statErr)
			}
		})
	}
}
