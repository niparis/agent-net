package daemon

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestCleanupEndedRetainsBranch(t *testing.T) {
	for _, state := range []string{"", "open", "stopped", "merged"} {
		t.Run(state, func(t *testing.T) {
			f := newEndedFixture(t)
			dir := f.endWorker("w_retained", "opencode")
			head := cleanupCommit(t, dir, "work", "saved")
			branch := "agent-net/w_retained"
			if state != "" {
				f.changes[branch] = []protocol.ChangeView{endedChange("ch_1", state, "", head, time.Now())}
			}
			f.clean()
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Fatalf("folder remains: %v", err)
			}
			if got := gitOutT(t, f.repo, "rev-parse", branch); got != head {
				t.Fatalf("branch head %s, want %s", got, head)
			}
		})
	}
}

func TestCleanupKeepsDirtyAndLiveWorktrees(t *testing.T) {
	for _, kind := range []string{"untracked", "tracked", "live", "process", "process-check-error"} {
		t.Run(kind, func(t *testing.T) {
			repo := newRepo(t, "shop")
			root := t.TempDir()
			dir := cleanupAddWorktree(t, repo, root, "w_keep")
			d := &Daemon{cfg: Config{StateDir: root, testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }}, workers: map[string]*worker{}}
			switch kind {
			case "untracked":
				if err := os.WriteFile(filepath.Join(dir, "extra"), []byte("work"), 0600); err != nil {
					t.Fatal(err)
				}
			case "tracked":
				if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("changed"), 0600); err != nil {
					t.Fatal(err)
				}
			case "process-check-error":
				d.cfg.testCleanupProcessCWDs = func() ([]string, error) { return nil, errors.New("unavailable") }
			case "process":
				d.cfg.testCleanupProcessCWDs = func() ([]string, error) { return []string{dir}, nil }
			case "live":
				d.workers["w_keep"] = &worker{}
			}
			err := d.cleanupWorktree(context.Background(), cleanupCandidate("w_keep", repo, dir), time.Now())
			if (err != nil) != (kind == "process-check-error") {
				t.Fatalf("cleanup error: %v", err)
			}
			if _, err := os.Stat(dir); err != nil {
				t.Fatalf("folder removed: %v", err)
			}
		})
	}
}

// Only the process started by this test is inspected.
func TestCleanupKeepsFolderUsedByProcess(t *testing.T) {
	repo := newRepo(t, "shop")
	root := t.TempDir()
	dir := cleanupAddWorktree(t, repo, root, "w_process")
	cmd := exec.Command("cat")
	cmd.Dir = dir
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close(); _ = cmd.Wait() }()
	readCWD := func() ([]string, error) {
		return []string{processCWDs([]int{cmd.Process.Pid})[cmd.Process.Pid]}, nil
	}
	paths, _ := readCWD()
	if paths[0] == "" {
		t.Skip("cannot inspect test process working directory")
	}
	d := &Daemon{cfg: Config{StateDir: root, testCleanupProcessCWDs: readCWD}, workers: map[string]*worker{}}
	if err := d.cleanupWorktree(context.Background(), cleanupCandidate("w_process", repo, dir), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("process worktree removed: %v", err)
	}
}

func TestCleanupRemovesIgnoredBuildOutputs(t *testing.T) {
	repo := newRepo(t, "shop")
	root := t.TempDir()
	dir := cleanupAddWorktree(t, repo, root, "w_build")
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".godot/\nbuild-bin\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "add", ".gitignore")
	gitIn(t, dir, "commit", "-qm", "ignore build output")
	head := gitOutT(t, dir, "rev-parse", "HEAD")
	if err := os.MkdirAll(filepath.Join(dir, ".godot"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".godot/cache", "build-bin"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("generated"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	d := &Daemon{cfg: Config{StateDir: root, testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }}, workers: map[string]*worker{}}
	if err := d.cleanupWorktree(context.Background(), cleanupCandidate("w_build", repo, dir), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("worktree remains: %v", err)
	}
	if got := gitOutT(t, repo, "rev-parse", "agent-net/w_build"); got != head {
		t.Fatalf("branch head %s, want %s", got, head)
	}
}
