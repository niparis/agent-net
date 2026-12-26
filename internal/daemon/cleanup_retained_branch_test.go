package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCleanupEndedRetainsBranch(t *testing.T) {
	for _, state := range []string{"", "open", "stopped", "merged"} {
		t.Run(state, func(t *testing.T) {
			repo := newRepo(t, "shop")
			root := t.TempDir()
			dir := cleanupAddWorktree(t, repo, root, "w_retained")
			head := cleanupCommit(t, dir, "work", "saved")
			d := &Daemon{cfg: Config{StateDir: root}, workers: map[string]*worker{}}
			w := cleanupCandidate("w_retained", repo, dir)
			w.ChangeState = state
			if err := d.cleanupWorktree(context.Background(), w, time.Now()); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatalf("folder remains: %v", err)
			}
			if got := gitOutT(t, repo, "rev-parse", w.Branch); got != head {
				t.Fatalf("branch head %s, want %s", got, head)
			}
		})
	}
}

func TestCleanupKeepsDirtyAndLiveWorktrees(t *testing.T) {
	for _, kind := range []string{"untracked", "ignored", "tracked", "live"} {
		t.Run(kind, func(t *testing.T) {
			repo := newRepo(t, "shop")
			root := t.TempDir()
			dir := cleanupAddWorktree(t, repo, root, "w_keep")
			d := &Daemon{cfg: Config{StateDir: root}, workers: map[string]*worker{}}
			switch kind {
			case "untracked":
				if err := os.WriteFile(filepath.Join(dir, "extra"), []byte("work"), 0600); err != nil {
					t.Fatal(err)
				}
			case "ignored":
				if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("extra\n"), 0600); err != nil {
					t.Fatal(err)
				}
				gitIn(t, dir, "add", ".gitignore")
				gitIn(t, dir, "commit", "-qm", "ignore")
				if err := os.WriteFile(filepath.Join(dir, "extra"), []byte("work"), 0600); err != nil {
					t.Fatal(err)
				}
			case "tracked":
				if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("changed"), 0600); err != nil {
					t.Fatal(err)
				}
			case "live":
				d.workers["w_keep"] = &worker{}
			}
			if err := d.cleanupWorktree(context.Background(), cleanupCandidate("w_keep", repo, dir), time.Now()); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(dir); err != nil {
				t.Fatalf("folder removed: %v", err)
			}
		})
	}
}
