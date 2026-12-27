package daemon

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// newRepoWithOrigin creates a temp repo with a bare local origin remote and
// pushes main to origin/main.
func newRepoWithOrigin(t *testing.T, name string) (repo, origin string) {
	t.Helper()
	repo = newRepo(t, name)
	origin = filepath.Join(t.TempDir(), name+".git")
	gitIn(t, repo, "init", "--bare", "-q", origin)
	gitIn(t, repo, "remote", "add", "origin", origin)
	gitIn(t, repo, "push", "-q", "-u", "origin", "main")
	gitIn(t, repo, "remote", "set-head", "origin", "main")
	return repo, origin
}

// ageWorktree sets the mtime of every entry inside dir to ts (bottom-up).
func ageWorktree(t *testing.T, dir string, ts time.Time) {
	t.Helper()
	var paths []string
	if err := filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		paths = append(paths, p)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for i := len(paths) - 1; i >= 0; i-- {
		if err := os.Chtimes(paths[i], ts, ts); err != nil {
			t.Fatal(err)
		}
	}
}

func startExternalCleanupNode(t *testing.T, now time.Time, repo string) (*workerNode, *bytes.Buffer) {
	t.Helper()
	var logs bytes.Buffer
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.testCleanupNow = func() time.Time { return now }
		c.testCleanupProcessCWDs = func() ([]string, error) { return nil, nil }
	})
	w.d.log = log.New(&logs, "", 0)
	w.register(t, repo)
	return w, &logs
}

func addExternalWorktree(t *testing.T, repo, parent, name string, args ...string) string {
	t.Helper()
	dir := filepath.Join(parent, name)
	cmdArgs := append([]string{"worktree", "add", "-q"}, args...)
	cmdArgs = append(cmdArgs, dir)
	gitIn(t, repo, cmdArgs...)
	return dir
}

func TestExternalWorktreeCleanupRemovesMergedCleanIdle(t *testing.T) {
	t.Parallel()
	now := time.Now()
	old := now.Add(-orphanAgentNetTmpAge - time.Hour)
	repo, _ := newRepoWithOrigin(t, "project")
	w, logs := startExternalCleanupNode(t, now, repo)

	extRoot := t.TempDir()
	wt := addExternalWorktree(t, repo, extRoot, "wave-merged", "-b", "release/p202")
	// Add ignored build output (like Rust target/) to ensure it does not block removal.
	if err := os.WriteFile(filepath.Join(wt, ".gitignore"), []byte("target/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, wt, "add", ".gitignore")
	gitIn(t, wt, "commit", "-qm", "ignore target")
	gitIn(t, repo, "merge", "-q", "--ff-only", "release/p202")
	gitIn(t, repo, "push", "-q", "origin", "main")
	if err := os.MkdirAll(filepath.Join(wt, "target", "release"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "target", "release", "app"), make([]byte, 2048), 0o644); err != nil {
		t.Fatal(err)
	}
	ageWorktree(t, wt, old)

	// Also verify a detached HEAD worktree merged into origin/main is removed.
	detached := filepath.Join(extRoot, "wave-detached")
	gitIn(t, repo, "worktree", "add", "-q", "--detach", detached, "origin/main")
	ageWorktree(t, detached, old)

	w.d.cleanupProjects(context.Background())

	for _, gone := range []string{wt, detached} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("merged clean idle worktree remains: %s (err=%v)\nlogs:\n%s", gone, err, logs.String())
		}
		if out := gitOutT(t, repo, "worktree", "list", "--porcelain"); strings.Contains(out, gone) {
			t.Errorf("removed worktree still listed by git: %s\n%s", gone, out)
		}
	}
	if !strings.Contains(logs.String(), "freed=") {
		t.Errorf("expected removal log line with freed bytes, got:\n%s", logs.String())
	}
	// The main worktree must always remain.
	if _, err := os.Stat(repo); err != nil {
		t.Errorf("main worktree removed: %v", err)
	}
	// Branch ref is kept.
	if _, err := gitOut(context.Background(), repo, "show-ref", "--verify", "refs/heads/release/p202"); err != nil {
		t.Errorf("merged branch ref was deleted: %v", err)
	}
}

func TestExternalWorktreeCleanupKeepsProtectedWorktrees(t *testing.T) {
	t.Parallel()
	now := time.Now()
	old := now.Add(-orphanAgentNetTmpAge - time.Hour)
	repo, _ := newRepoWithOrigin(t, "project")
	w, logs := startExternalCleanupNode(t, now, repo)
	extRoot := t.TempDir()

	// 1. Uncommitted tracked change.
	dirtyTracked := addExternalWorktree(t, repo, extRoot, "dirty-tracked", "-b", "feat/dirty-tracked")
	if err := os.WriteFile(filepath.Join(dirtyTracked, "README.md"), []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ageWorktree(t, dirtyTracked, old)

	// 2. Non-ignored untracked file.
	dirtyUntracked := addExternalWorktree(t, repo, extRoot, "dirty-untracked", "-b", "feat/dirty-untracked")
	if err := os.WriteFile(filepath.Join(dirtyUntracked, "scratch.txt"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ageWorktree(t, dirtyUntracked, old)

	// 3. Unmerged branch.
	unmerged := addExternalWorktree(t, repo, extRoot, "unmerged", "-b", "feat/unmerged")
	cleanupCommit(t, unmerged, "unique.txt", "only here")
	ageWorktree(t, unmerged, old)

	// 4. Locked worktree (merged, clean, idle).
	locked := addExternalWorktree(t, repo, extRoot, "locked", "-b", "feat/locked")
	gitIn(t, repo, "worktree", "lock", "--reason", "do not touch", locked)
	ageWorktree(t, locked, old)

	// 5. Recently touched worktree (merged, clean, unlocked).
	recent := addExternalWorktree(t, repo, extRoot, "recent", "-b", "feat/recent")
	ageWorktree(t, recent, now.Add(-30*time.Minute))

	// 6. Live session's cwd (merged, clean, idle, unlocked).
	sessionWT := addExternalWorktree(t, repo, extRoot, "session-cwd", "-b", "feat/session-cwd")
	ageWorktree(t, sessionWT, old)
	w.d.mu.Lock()
	w.d.sessions["claude:live-1"] = &localSession{
		sessionID: "s_live",
		info:      protocol.SessionInfo{Harness: "claude", NativeID: "live-1", Cwd: sessionWT, Status: "idle"},
	}
	w.d.mu.Unlock()

	// 7. Worktree with an open file handle held by this process (cwd is elsewhere).
	openFileWT := addExternalWorktree(t, repo, extRoot, "open-file", "-b", "feat/open-file")
	ageWorktree(t, openFileWT, old)
	fh, err := os.Open(filepath.Join(openFileWT, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fh.Close() }()

	// 8. Owner / merger worktree.
	ownerWT := addExternalWorktree(t, repo, extRoot, "owner-wt", "-b", "feat/owner-wt")
	w.d.markOwnerWorktree(ownerWT)
	ageWorktree(t, ownerWT, old)

	w.d.cleanupProjects(context.Background())

	for name, path := range map[string]string{
		"dirty-tracked":   dirtyTracked,
		"dirty-untracked": dirtyUntracked,
		"unmerged":        unmerged,
		"locked":          locked,
		"recent":          recent,
		"session-cwd":     sessionWT,
		"open-file":       openFileWT,
		"owner-wt":        ownerWT,
	} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s worktree should be kept, but stat failed: %v\nlogs:\n%s", name, err, logs.String())
		}
	}
}

func TestExternalWorktreeCleanupPrunesDeletedEntry(t *testing.T) {
	t.Parallel()
	now := time.Now()
	repo, _ := newRepoWithOrigin(t, "project")
	w, logs := startExternalCleanupNode(t, now, repo)
	extRoot := t.TempDir()

	deleted := addExternalWorktree(t, repo, extRoot, "already-gone", "-b", "feat/gone")
	if err := os.RemoveAll(deleted); err != nil {
		t.Fatal(err)
	}
	if out := gitOutT(t, repo, "worktree", "list", "--porcelain"); !strings.Contains(out, deleted) {
		t.Fatalf("expected deleted worktree to start registered:\n%s", out)
	}

	w.d.cleanupProjects(context.Background())

	if out := gitOutT(t, repo, "worktree", "list", "--porcelain"); strings.Contains(out, deleted) {
		t.Errorf("prunable worktree entry was not pruned:\n%s\nlogs:\n%s", out, logs.String())
	}
}

func TestExternalWorktreeCleanupKeepsWhenNoOriginDefault(t *testing.T) {
	t.Parallel()
	now := time.Now()
	old := now.Add(-orphanAgentNetTmpAge - time.Hour)
	repo := newRepo(t, "no-origin")
	w, logs := startExternalCleanupNode(t, now, repo)
	extRoot := t.TempDir()

	wt := addExternalWorktree(t, repo, extRoot, "merged-local-only", "-b", "feat/local")
	ageWorktree(t, wt, old)

	w.d.cleanupProjects(context.Background())

	if _, err := os.Stat(wt); err != nil {
		t.Errorf("worktree removed without origin default branch: %v\nlogs:\n%s", err, logs.String())
	}
}

func TestExternalWorktreeCleanupKeepsWhenOpenFileCheckErrors(t *testing.T) {
	t.Parallel()
	now := time.Now()
	old := now.Add(-orphanAgentNetTmpAge - time.Hour)
	repo, _ := newRepoWithOrigin(t, "project")
	var logs bytes.Buffer
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.testCleanupNow = func() time.Time { return now }
		c.testCleanupProcessCWDs = func() ([]string, error) { return nil, nil }
		c.testCleanupOpenPaths = func() ([]string, error) { return nil, errors.New("lsof unavailable") }
	})
	w.d.log = log.New(&logs, "", 0)
	w.register(t, repo)

	wt := addExternalWorktree(t, repo, t.TempDir(), "open-err", "-b", "feat/open-err")
	ageWorktree(t, wt, old)

	w.d.cleanupProjects(context.Background())

	if _, err := os.Stat(wt); err != nil {
		t.Errorf("worktree removed despite open-file check error: %v\nlogs:\n%s", err, logs.String())
	}
}

func TestExternalWorktreeCleanupSkipsManagedDirs(t *testing.T) {
	t.Parallel()
	now := time.Now()
	old := now.Add(-orphanAgentNetTmpAge - time.Hour)
	repo, _ := newRepoWithOrigin(t, "project")
	w, logs := startExternalCleanupNode(t, now, repo)

	workerDir := filepath.Join(w.cfg.StateDir, "worktrees", "w_managed")
	if err := os.MkdirAll(filepath.Dir(workerDir), 0o700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "worktree", "add", "-q", "-b", "agent-net/w_managed", workerDir)
	ageWorktree(t, workerDir, old)

	mergerDir := filepath.Join(w.cfg.StateDir, "mergers", "project")
	if err := os.MkdirAll(filepath.Dir(mergerDir), 0o700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "worktree", "add", "-q", "--detach", mergerDir, "origin/main")
	ageWorktree(t, mergerDir, old)

	if err := w.d.cleanupProjectWorktrees(context.Background(), repo, "", now); err != nil {
		t.Fatalf("cleanupProjectWorktrees error: %v", err)
	}

	for name, dir := range map[string]string{"worker": workerDir, "merger": mergerDir} {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("%s worktree should be skipped by external cleanup, got err: %v\nlogs:\n%s", name, err, logs.String())
		}
	}
}

func TestParseLsofPaths(t *testing.T) {
	t.Parallel()
	out := []byte("p100\nn/tmp/wt/file.txt\nn127.0.0.1:8080\np200\nn/tmp/wt/file.txt\nn/other/path\n")
	paths, saw := parseLsofPaths(out, 200)
	if !saw {
		t.Fatal("expected target PID 200 to be seen")
	}
	if len(paths) != 2 {
		t.Fatalf("got %d unique paths (%v), want 2", len(paths), paths)
	}
	if _, sawMissing := parseLsofPaths(out, 999); sawMissing {
		t.Fatal("expected missing PID 999 not to be seen")
	}
}

func TestParseWorktreeListPorcelain(t *testing.T) {
	t.Parallel()
	data := strings.Join([]string{
		"worktree /repo/main",
		"HEAD aaa",
		"branch refs/heads/main",
		"",
		"worktree /tmp/with space",
		"HEAD bbb",
		"detached",
		"locked reason here",
		"",
		"worktree /tmp/gone",
		"HEAD ccc",
		"branch refs/heads/old",
		"prunable gitdir file points to non-existent location",
		"",
	}, "\x00")
	wts := parseWorktreeListPorcelain(data)
	if len(wts) != 3 {
		t.Fatalf("got %d worktrees, want 3: %+v", len(wts), wts)
	}
	if wts[1].path != "/tmp/with space" || !wts[1].detached || !wts[1].locked {
		t.Fatalf("unexpected detached/locked entry: %+v", wts[1])
	}
	if wts[2].path != "/tmp/gone" || !wts[2].prunable || wts[2].branch != "refs/heads/old" {
		t.Fatalf("unexpected prunable entry: %+v", wts[2])
	}
}

func TestExternalWorktreeCleanupRewrittenHistory(t *testing.T) {
	for _, tc := range []struct {
		name  string
		merge bool
		land  bool
	}{
		{name: "rebased", land: true},
		{name: "merge-tree-landed", merge: true, land: true},
		{name: "unlanded"},
		{name: "merge-with-unlanded-change", merge: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			repo, _ := newRepoWithOrigin(t, "project")
			w, logs := startExternalCleanupNode(t, now, repo)
			wt := addExternalWorktree(t, repo, t.TempDir(), "wave", "--detach")
			base := gitOutT(t, wt, "rev-parse", "HEAD")
			cleanupCommit(t, wt, "wave.txt", "wave change")
			change := gitOutT(t, wt, "rev-parse", "HEAD")
			if tc.merge {
				if !tc.land {
					cleanupCommit(t, wt, "extra.txt", "unlanded merge change")
				}
				tree := gitOutT(t, wt, "rev-parse", "HEAD^{tree}")
				merge := gitOutT(t, wt, "commit-tree", tree, "-p", base, "-p", change, "-m", "wave merge")
				gitIn(t, wt, "reset", "--hard", merge)
			}
			if tc.land || tc.merge {
				cleanupCommit(t, repo, "other.txt", "main change")
				gitIn(t, repo, "cherry-pick", change)
				if tc.merge && tc.land {
					// Match the wave tree while keeping a different commit identity.
					gitIn(t, repo, "rm", "-q", "other.txt")
					gitIn(t, repo, "commit", "-qm", "match wave tree")
				}
				gitIn(t, repo, "push", "-q", "origin", "main")
			}
			ageWorktree(t, wt, now.Add(-orphanAgentNetTmpAge-time.Hour))
			if err := w.d.cleanupProjectWorktrees(context.Background(), repo, "", now); err != nil {
				t.Fatal(err)
			}
			_, err := os.Stat(wt)
			if tc.land && !os.IsNotExist(err) {
				t.Errorf("landed worktree remains: %v\n%s", err, logs.String())
			} else if !tc.land && err != nil {
				t.Errorf("unlanded worktree removed: %v\n%s", err, logs.String())
			}
		})
	}
}

func TestExternalWorktreeCleanupRemoteTrackingBranch(t *testing.T) {
	now := time.Now()
	repo, _ := newRepoWithOrigin(t, "project")
	w, logs := startExternalCleanupNode(t, now, repo)
	root := t.TempDir()
	wave := addExternalWorktree(t, repo, root, "wave", "--detach")
	cleanupCommit(t, wave, "wave.txt", "trial")
	gitIn(t, wave, "push", "origin", "HEAD:refs/heads/merge-check/x")
	unpushed := addExternalWorktree(t, repo, root, "unpushed", "--detach")
	gitIn(t, unpushed, "reset", "--hard", "origin/merge-check/x")
	cleanupCommit(t, unpushed, "extra.txt", "not pushed")
	for _, path := range []string{wave, unpushed} {
		ageWorktree(t, path, now.Add(-orphanAgentNetTmpAge-time.Hour))
	}
	if err := w.d.cleanupProjectWorktrees(context.Background(), repo, "", now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wave); !os.IsNotExist(err) {
		t.Errorf("remote-tracked worktree remains: %v\n%s", err, logs.String())
	}
	if _, err := os.Stat(unpushed); err != nil {
		t.Errorf("worktree with unpushed commit removed: %v\n%s", err, logs.String())
	}
}
