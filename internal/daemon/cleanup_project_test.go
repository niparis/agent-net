package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/claudetrust"
	"github.com/niparis/agent-net/internal/protocol"
)

func TestCleanupWorktreeEndTimePersists(t *testing.T) {
	t.Parallel()
	st, err := openState(seededStateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	row := workerRow{ID: "w_example", Harness: "test", Project: "test", Path: "/project", MainPath: "/project", Worktree: "/state/worktrees/w_example", Branch: "agent-net/w_example", EndedReason: "stopped", StartedAt: time.Now(), LastActive: time.Now()}
	if err := st.saveWorker(row); err != nil {
		t.Fatal(err)
	}
	if err := st.deleteWorker(row.ID); err != nil {
		t.Fatal(err)
	}
	entries, err := st.cleanupWorktrees("/project")
	if err != nil || len(entries) != 1 || entries[0].EndedAt.IsZero() {
		t.Fatalf("ended worktree not preserved: %+v %v", entries, err)
	}
}

func TestCleanupWorktreeObservesLegacy(t *testing.T) {
	t.Parallel()
	project := newRepo(t, "project")
	stateDir := seededStateDir(t)
	dir := filepath.Join(stateDir, "worktrees", "w_legacy")
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/w_legacy", dir)
	st, err := openState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	d := &Daemon{cfg: Config{StateDir: stateDir, testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }}, st: st, workers: map[string]*worker{}}
	now := time.Now()
	if err := d.observeLegacyWorktrees(context.Background(), project, now); err != nil {
		t.Fatal(err)
	}
	entries, err := st.cleanupWorktrees(project)
	if err != nil || len(entries) != 1 || entries[0].ID != "w_legacy" || entries[0].EndedAt.Before(now) {
		t.Fatalf("legacy: %+v %v", entries, err)
	}
	if err := d.cleanupWorktree(context.Background(), entries[0], now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("merged legacy worktree remains: %v", err)
	}
}

func TestCleanupWorktreeKeepsQueuedBranch(t *testing.T) {
	t.Parallel()
	project := newRepo(t, "project")
	stateDir := seededStateDir(t)
	dir := filepath.Join(stateDir, "worktrees", "w_old")
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/w_old", dir)
	st, err := openState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	d := &Daemon{cfg: Config{StateDir: stateDir, testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }}, st: st, workers: map[string]*worker{}}
	candidate := cleanupWorktree{ID: "w_old", Project: project, Path: dir, Branch: "agent-net/w_old", EndedAt: time.Now().Add(-25 * time.Hour)}
	if _, err := st.db.Exec(`INSERT INTO cleanup_worktrees(worker_id,project,path,branch,ended_at) VALUES(?,?,?,?,?)`, candidate.ID, candidate.Project, candidate.Path, candidate.Branch, candidate.EndedAt.UnixNano()); err != nil {
		t.Fatal(err)
	}
	// A start that needs the branch waits at the gateway.
	d.holdWorktrees("project", "", "agent-net/w_old")
	if err := d.cleanupWorktree(context.Background(), candidate, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("held worktree removed: %v", err)
	}
}

func TestCleanupWorktreeKeepsPersistedRunning(t *testing.T) {
	t.Parallel()
	project := newRepo(t, "project")
	stateDir := seededStateDir(t)
	dir := filepath.Join(stateDir, "worktrees", "w_running")
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/w_running", dir)
	st, err := openState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	row := workerRow{ID: "w_running", Harness: "test", Project: "project", Path: dir, MainPath: project, Worktree: dir, Branch: "agent-net/w_running", StartedAt: time.Now(), LastActive: time.Now()}
	if err := st.saveWorker(row); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{cfg: Config{StateDir: stateDir, testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }}, st: st, workers: map[string]*worker{}}
	candidate := cleanupWorktree{ID: row.ID, Project: project, Path: dir, Branch: row.Branch, EndedAt: time.Now().Add(-25 * time.Hour)}
	if err := d.cleanupWorktree(context.Background(), candidate, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("running worktree removed: %v", err)
	}
}

func TestCleanupWorktreeRemovesLedger(t *testing.T) {
	t.Parallel()
	project := newRepo(t, "project")
	stateDir := seededStateDir(t)
	dir := filepath.Join(stateDir, "worktrees", "w_done")
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/w_done", dir)
	st, err := openState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	row := workerRow{ID: "w_done", Harness: "test", Project: "project", Path: dir, MainPath: project, Worktree: dir, Branch: "agent-net/w_done", StartedAt: time.Now(), LastActive: time.Now(), EndedReason: "stopped"}
	if err := st.saveWorker(row); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-25 * time.Hour)
	if _, err := st.db.Exec(`UPDATE cleanup_worktrees SET ended_at=? WHERE worker_id=?`, old.UnixNano(), row.ID); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{cfg: Config{StateDir: stateDir, testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }}, st: st, workers: map[string]*worker{}}
	candidate := cleanupWorktree{ID: row.ID, Project: project, Path: dir, Branch: row.Branch, EndedAt: old}
	if err := d.cleanupWorktree(context.Background(), candidate, time.Now()); err != nil {
		t.Fatal(err)
	}
	entries, err := st.cleanupWorktrees(project)
	if err != nil || len(entries) != 0 {
		t.Fatalf("cleanup ledger remains: %+v %v", entries, err)
	}
}

func TestCleanupWorktreeKeepsDifferentCheckedOutBranch(t *testing.T) {
	t.Parallel()
	project := newRepo(t, "project")
	stateDir := t.TempDir()
	dir := filepath.Join(stateDir, "worktrees", "w_changed")
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/w_changed", dir)
	gitIn(t, dir, "checkout", "-q", "-b", "different")
	d := &Daemon{cfg: Config{StateDir: stateDir, testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }}, workers: map[string]*worker{}}
	candidate := cleanupWorktree{ID: "w_changed", Project: project, Path: dir, Branch: "agent-net/w_changed", EndedAt: time.Now().Add(-25 * time.Hour)}
	if err := d.cleanupWorktree(context.Background(), candidate, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("worktree on different branch removed: %v", err)
	}
}

func TestCleanupWorktreeBranchWhenWorktreeAlreadyGone(t *testing.T) {
	t.Parallel()
	project := newRepo(t, "project")
	stateDir := t.TempDir()
	dir := filepath.Join(stateDir, "worktrees", "w_gone")
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/w_gone", dir)
	gitIn(t, project, "worktree", "remove", dir)
	d := &Daemon{cfg: Config{StateDir: stateDir, testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }}, workers: map[string]*worker{}}
	candidate := cleanupWorktree{ID: "w_gone", Project: project, Path: dir, Branch: "agent-net/w_gone", EndedAt: time.Now().Add(-25 * time.Hour)}
	if err := d.cleanupWorktree(context.Background(), candidate, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := gitOut(context.Background(), project, "show-ref", "--verify", "refs/heads/agent-net/w_gone"); err != nil {
		t.Fatal("worker branch missing")
	}
}

func TestCleanupWorktreeForgetsAlreadyRemoved(t *testing.T) {
	t.Parallel()
	project := newRepo(t, "project")
	stateDir := seededStateDir(t)
	dir := filepath.Join(stateDir, "worktrees", "w_removed")
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/w_removed", dir)
	st, err := openState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	row := workerRow{ID: "w_removed", Harness: "test", Project: "project", Path: dir, MainPath: project, Worktree: dir, Branch: "agent-net/w_removed", StartedAt: time.Now(), LastActive: time.Now(), EndedReason: "stopped"}
	if err := st.saveWorker(row); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-25 * time.Hour)
	if _, err := st.db.Exec(`UPDATE cleanup_worktrees SET ended_at=? WHERE worker_id=?`, old.UnixNano(), row.ID); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "remove", dir)
	gitIn(t, project, "branch", "-D", "agent-net/w_removed")
	d := &Daemon{cfg: Config{StateDir: stateDir, testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }}, st: st, workers: map[string]*worker{}}
	candidate := cleanupWorktree{ID: row.ID, Project: project, Path: dir, Branch: row.Branch, EndedAt: old}
	if err := d.cleanupWorktree(context.Background(), candidate, time.Now()); err != nil {
		t.Fatal(err)
	}
	entries, err := st.cleanupWorktrees(project)
	if err != nil || len(entries) != 0 {
		t.Fatalf("ledger: %+v %v", entries, err)
	}
}

// A cleanup line in a project's worker.md is no longer honoured: the daemon
// only removes its own worker worktrees.
func TestCleanupIgnoresDeclaredFolders(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, func(c *Config) { c.testCleanupProcessCWDs = func() ([]string, error) { return nil, nil } })
	project := newRepo(t, "project")
	w.register(t, project)
	if err := os.MkdirAll(filepath.Join(project, ".agent-net"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".agent-net", "worker.md"), []byte("cleanup: build 2h\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(project, "build")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "old")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}
	w.d.cleanupProjects(context.Background())
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("declared folder trimmed: %v", err)
	}
}

func TestCleanupWorktreeKeepsRecentlyRestarted(t *testing.T) {
	t.Parallel()
	project := newRepo(t, "project")
	stateDir := seededStateDir(t)
	dir := filepath.Join(stateDir, "worktrees", "w_recent")
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/w_recent", dir)
	st, err := openState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	row := workerRow{ID: "w_recent", Harness: "test", Project: "project", Path: dir, MainPath: project, Worktree: dir, Branch: "agent-net/w_recent", StartedAt: time.Now(), LastActive: time.Now(), EndedReason: "stopped"}
	if err := st.saveWorker(row); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{cfg: Config{StateDir: stateDir, testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }}, st: st, workers: map[string]*worker{}}
	candidate := cleanupWorktree{ID: row.ID, Project: project, Path: dir, Branch: row.Branch, EndedAt: time.Now().Add(-25 * time.Hour)}
	if err := d.cleanupWorktree(context.Background(), candidate, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("recently ended worktree removed: %v", err)
	}
}

func TestCleanupWorktreeKeepsStartingBase(t *testing.T) {
	t.Parallel()
	project := newRepo(t, "project")
	stateDir := t.TempDir()
	dir := filepath.Join(stateDir, "worktrees", "w_base")
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/w_base", dir)
	d := &Daemon{cfg: Config{StateDir: stateDir, testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }}, workers: map[string]*worker{}}
	candidate := cleanupWorktree{ID: "w_base", Project: project, Path: dir, Branch: "agent-net/w_base", EndedAt: time.Now().Add(-25 * time.Hour)}
	d.reserveWorkerBase(candidate.Branch)
	if err := d.cleanupWorktree(context.Background(), candidate, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("starting base removed: %v", err)
	}
	d.releaseWorkerBase(candidate.Branch)
	if err := d.cleanupWorktree(context.Background(), candidate, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("released base remains: %v", err)
	}
}

func TestCleanupStartingBranchReservedByAdmission(t *testing.T) {
	t.Parallel()
	st, err := openState(seededStateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	d := &Daemon{st: st, cfg: Config{Workers: WorkerSettings{StartGap: -1}, LoadProbe: func() MachineLoad { return roomyLoad() }}, workers: map[string]*worker{}}
	branch := "agent-net/w_base"
	if why, ok := d.admitStart("opencode", "", branch); !ok {
		t.Fatalf("start did not admit: %s", why)
	}
	if d.startingBases[branch] != 1 {
		t.Fatal("admitted base not reserved")
	}
	d.releaseWorkerBase(branch)
	if d.startingBases[branch] != 0 {
		t.Fatal("base reservation not released")
	}
}

func TestCleanupWorktreeKeepsBranchCheckedOutElsewhere(t *testing.T) {
	t.Parallel()
	project := newRepo(t, "project")
	stateDir := t.TempDir()
	dir := filepath.Join(stateDir, "worktrees", "w_shared")
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/w_shared", dir)
	other := filepath.Join(t.TempDir(), "other")
	gitIn(t, project, "worktree", "add", "-q", "--force", other, "agent-net/w_shared")
	d := &Daemon{cfg: Config{StateDir: stateDir, testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }}, workers: map[string]*worker{}}
	candidate := cleanupWorktree{ID: "w_shared", Project: project, Path: dir, Branch: "agent-net/w_shared", EndedAt: time.Now().Add(-25 * time.Hour)}
	if err := d.cleanupWorktree(context.Background(), candidate, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("shared branch worktree removed: %v", err)
	}
}

func TestCleanupWorktreeRemovesClaudeTrust(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	project := newRepo(t, "project")
	stateDir := t.TempDir()
	dir := filepath.Join(stateDir, "worktrees", "w_claude")
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/w_claude", dir)
	if err := claudetrust.Set(dir); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{cfg: Config{StateDir: stateDir, testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }}, workers: map[string]*worker{}}
	candidate := cleanupWorktree{ID: "w_claude", Project: project, Path: dir, Branch: "agent-net/w_claude", Harness: "claude", EndedAt: time.Now().Add(-25 * time.Hour)}
	if err := d.cleanupWorktree(context.Background(), candidate, time.Now()); err != nil {
		t.Fatal(err)
	}
	trusted, err := claudetrust.Trusted(dir)
	if err != nil || trusted {
		t.Fatalf("trust remains: %v %v", trusted, err)
	}
}

func TestCleanupRegisteredProjectRemovesEndedWorktree(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, func(c *Config) { c.testCleanupProcessCWDs = func() ([]string, error) { return nil, nil } })
	project := newRepo(t, "project")
	w.register(t, project)
	dir := filepath.Join(w.cfg.StateDir, "worktrees", "w_ended")
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/w_ended", dir)
	row := workerRow{ID: "w_ended", Harness: "test", Project: "project", Path: dir, MainPath: project, Worktree: dir, Branch: "agent-net/w_ended", StartedAt: time.Now(), LastActive: time.Now(), EndedReason: "stopped"}
	if err := w.d.st.saveWorker(row); err != nil {
		t.Fatal(err)
	}
	w.d.cleanupProjects(context.Background())
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("ended worktree remains: %v", err)
	}
	if _, err := gitOut(context.Background(), project, "show-ref", "--verify", "refs/heads/agent-net/w_ended"); err != nil {
		t.Fatal("worker branch missing")
	}
}

func TestCleanupSeenProjectRemovesEndedWorktree(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, func(c *Config) { c.testCleanupProcessCWDs = func() ([]string, error) { return nil, nil } })
	project := newRepo(t, "project")
	helloPi(t, w.node, "p1", project, false)
	eventually(t, "project seen", func() bool {
		raw, err := w.d.call(context.Background(), "query.projects", struct{}{})
		return err == nil && strings.Contains(string(raw), `"source":"seen"`)
	})
	dir := filepath.Join(w.cfg.StateDir, "worktrees", "w_seen")
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/w_seen", dir)
	row := workerRow{ID: "w_seen", Harness: "test", Project: "project", Path: dir, MainPath: project, Worktree: dir, Branch: "agent-net/w_seen", StartedAt: time.Now(), LastActive: time.Now(), EndedReason: "stopped"}
	if err := w.d.st.saveWorker(row); err != nil {
		t.Fatal(err)
	}
	w.d.cleanupProjects(context.Background())
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("ended worktree in a seen project remains: %v", err)
	}
}

func TestCleanupWorktreeFindsPreviousCustomPrefix(t *testing.T) {
	t.Parallel()
	project := newRepo(t, "project")
	state := seededStateDir(t)
	dir := filepath.Join(state, "worktrees", "w_old")
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "add", "-q", "-b", "old-prefix/w_old", dir)
	st, err := openState(state)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	d := &Daemon{cfg: Config{StateDir: state, testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }}, st: st, workers: map[string]*worker{}}
	if err = d.observeLegacyWorktrees(context.Background(), project, time.Now()); err != nil {
		t.Fatal(err)
	}
	entries, err := st.cleanupWorktrees(project)
	if err != nil || len(entries) != 1 || entries[0].Branch != "old-prefix/w_old" {
		t.Fatalf("recorded: %+v %v", entries, err)
	}
	if err = d.cleanupWorktree(context.Background(), entries[0], time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("merged worktree remains: %v", err)
	}
}

func TestCleanupBranchValidatesRecordedPrefix(t *testing.T) {
	for _, tc := range []struct {
		branch string
		want   bool
	}{
		{"agent-net/w_1", true}, {"old/team/w_1", true}, {"-invalid/w_1", false}, {"old/../w_1", false}, {"old/w_2", false}, {"old/w_1/extra", false},
	} {
		if got := cleanupBranch(tc.branch, "w_1"); got != tc.want {
			t.Errorf("%q: %v", tc.branch, got)
		}
	}
}

func TestCleanupWorktreeStaleInitializingLockRemoved(t *testing.T) {
	t.Parallel()
	project := newRepo(t, "project")
	state := t.TempDir()
	dir := filepath.Join(state, "worktrees", "w_stale_init")
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/w_stale_init", dir)
	gitIn(t, project, "worktree", "lock", "--reason", "initializing", dir)
	lockFile := filepath.Join(project, ".git", "worktrees", "w_stale_init", "locked")
	if _, err := os.Stat(lockFile); err != nil {
		t.Fatalf("lock file missing: %v", err)
	}
	now := time.Now()
	stale := now.Add(-2 * time.Hour)
	if err := os.Chtimes(lockFile, stale, stale); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "merge", "-q", "--ff-only", "agent-net/w_stale_init")

	var logs bytes.Buffer
	d := &Daemon{cfg: Config{StateDir: state, testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }}, log: log.New(&logs, "", 0), workers: map[string]*worker{}}
	candidate := cleanupWorktree{ID: "w_stale_init", Project: project, Path: dir, Branch: "agent-net/w_stale_init", EndedAt: now.Add(-25 * time.Hour)}
	if err := d.cleanupWorktree(context.Background(), candidate, now); err != nil {
		t.Fatalf("stale initializing lock cleanup failed: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("worktree directory remains: %v", err)
	}
	if _, err := gitOut(context.Background(), project, "show-ref", "--verify", "refs/heads/agent-net/w_stale_init"); err != nil {
		t.Fatal("worker branch missing")
	}
	if !strings.Contains(logs.String(), "unlocked_stale=initializing") {
		t.Fatalf("log does not report unlocked_stale=initializing: %s", logs.String())
	}
}

func TestCleanupWorktreeFreshInitializingLockKept(t *testing.T) {
	t.Parallel()
	project := newRepo(t, "project")
	state := t.TempDir()
	dir := filepath.Join(state, "worktrees", "w_fresh_init")
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/w_fresh_init", dir)
	gitIn(t, project, "worktree", "lock", "--reason", "initializing", dir)
	lockFile := filepath.Join(project, ".git", "worktrees", "w_fresh_init", "locked")
	if _, err := os.Stat(lockFile); err != nil {
		t.Fatalf("lock file missing: %v", err)
	}
	now := time.Now()
	fresh := now.Add(-10 * time.Minute)
	if err := os.Chtimes(lockFile, fresh, fresh); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "merge", "-q", "--ff-only", "agent-net/w_fresh_init")

	var logs bytes.Buffer
	d := &Daemon{cfg: Config{StateDir: state, testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }}, log: log.New(&logs, "", 0), workers: map[string]*worker{}}
	candidate := cleanupWorktree{ID: "w_fresh_init", Project: project, Path: dir, Branch: "agent-net/w_fresh_init", EndedAt: now.Add(-25 * time.Hour)}
	if err := d.cleanupWorktree(context.Background(), candidate, now); err == nil {
		t.Fatal("expected error on fresh locked worktree, got nil")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("fresh locked worktree removed: %v", err)
	}
	if strings.Contains(logs.String(), "unlocked_stale=initializing") {
		t.Fatalf("fresh lock should not be unlocked: %s", logs.String())
	}
}

func TestCleanupWorktreeOtherLockReasonKept(t *testing.T) {
	t.Parallel()
	project := newRepo(t, "project")
	state := t.TempDir()
	dir := filepath.Join(state, "worktrees", "w_other_lock")
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/w_other_lock", dir)
	gitIn(t, project, "worktree", "lock", "--reason", "owner hold", dir)
	lockFile := filepath.Join(project, ".git", "worktrees", "w_other_lock", "locked")
	if _, err := os.Stat(lockFile); err != nil {
		t.Fatalf("lock file missing: %v", err)
	}
	now := time.Now()
	stale := now.Add(-2 * time.Hour)
	if err := os.Chtimes(lockFile, stale, stale); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "merge", "-q", "--ff-only", "agent-net/w_other_lock")

	var logs bytes.Buffer
	d := &Daemon{cfg: Config{StateDir: state, testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }}, log: log.New(&logs, "", 0), workers: map[string]*worker{}}
	candidate := cleanupWorktree{ID: "w_other_lock", Project: project, Path: dir, Branch: "agent-net/w_other_lock", EndedAt: now.Add(-25 * time.Hour)}
	if err := d.cleanupWorktree(context.Background(), candidate, now); err == nil {
		t.Fatal("expected error on worktree locked with other reason, got nil")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("worktree with other lock reason removed: %v", err)
	}
	if strings.Contains(logs.String(), "unlocked_stale=initializing") {
		t.Fatalf("other lock reason should not be unlocked: %s", logs.String())
	}
}

func TestCleanupWorktreeDirtyLockedKept(t *testing.T) {
	t.Parallel()
	project := newRepo(t, "project")
	state := t.TempDir()
	dir := filepath.Join(state, "worktrees", "w_dirty_locked")
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/w_dirty_locked", dir)
	gitIn(t, project, "worktree", "lock", "--reason", "initializing", dir)
	lockFile := filepath.Join(project, ".git", "worktrees", "w_dirty_locked", "locked")
	if _, err := os.Stat(lockFile); err != nil {
		t.Fatalf("lock file missing: %v", err)
	}
	now := time.Now()
	stale := now.Add(-2 * time.Hour)
	if err := os.Chtimes(lockFile, stale, stale); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "merge", "-q", "--ff-only", "agent-net/w_dirty_locked")
	if err := os.WriteFile(filepath.Join(dir, "dirty.txt"), []byte("dirty content"), 0600); err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	d := &Daemon{cfg: Config{StateDir: state, testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }}, log: log.New(&logs, "", 0), workers: map[string]*worker{}}
	candidate := cleanupWorktree{ID: "w_dirty_locked", Project: project, Path: dir, Branch: "agent-net/w_dirty_locked", EndedAt: now.Add(-25 * time.Hour)}
	if err := d.cleanupWorktree(context.Background(), candidate, now); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("dirty locked worktree removed: %v", err)
	}
	if strings.Contains(logs.String(), "unlocked_stale=initializing") {
		t.Fatalf("dirty worktree must not be unlocked: %s", logs.String())
	}
}

// A registered folder that is gone is logged when it goes missing and when it
// comes back, not on every pass. A folder that is not a git repository never
// logs.
func TestCleanupProjectsLogsMissingFolderOnStateChange(t *testing.T) {
	tmp := t.TempDir()
	missingPath := filepath.Join(tmp, "missing_proj")
	nonGitPath := filepath.Join(tmp, "nongit_proj")
	if err := os.MkdirAll(nonGitPath, 0700); err != nil {
		t.Fatal(err)
	}

	var logs bytes.Buffer
	clock := time.Now()
	nodeID := "node-1"

	projectsResult := protocol.ProjectsResult{
		Projects: []protocol.ProjectView{
			{NodeID: nodeID, Name: "missing", Path: missingPath},
			{NodeID: nodeID, Name: "nongit", Path: nonGitPath},
		},
	}
	rawProjects, _ := json.Marshal(projectsResult)

	d := &Daemon{
		cfg: Config{
			NodeID:   nodeID,
			StateDir: tmp,
			testGatewayCall: func(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
				if typ == "query.projects" {
					return rawProjects, true, nil
				}
				return nil, false, nil
			},
		},
		log:     log.New(&logs, "", 0),
		workers: map[string]*worker{},
		testCleanupNow: func() time.Time {
			return clock
		},
	}

	// pass runs one cleanup pass from a clean log and returns what it logged.
	pass := func() string {
		logs.Reset()
		d.cleanupProjects(context.Background())
		return logs.String()
	}

	// Pass 1 logs the missing folder once. A folder that is not a git repo is
	// skipped without a log line: it is not a failure.
	out1 := pass()
	if got := strings.Count(out1, `project="`+missingPath+`" error=the folder does not exist`); got != 1 {
		t.Fatalf("pass 1 logged the missing folder %d times, want once: %s", got, out1)
	}
	if strings.Contains(out1, nonGitPath) {
		t.Fatalf("pass 1 logged a folder that is not a git repository: %s", out1)
	}

	// Later passes with no change in state log nothing, however much time
	// passes.
	clock = clock.Add(25 * time.Hour)
	if out := pass(); strings.Contains(out, missingPath) || strings.Contains(out, nonGitPath) {
		t.Fatalf("a pass with the folder still missing logged: %s", out)
	}

	// The folder comes back: one line says so, and the folder is then checked
	// as usual. It is not a git repo, so nothing else is logged.
	if err := os.MkdirAll(missingPath, 0700); err != nil {
		t.Fatal(err)
	}
	if out := pass(); strings.Count(out, `project="`+missingPath+`": the folder is back`) != 1 || strings.Contains(out, "does not exist") {
		t.Fatalf("returned folder: want one 'is back' line, got: %s", out)
	}
	if out := pass(); strings.Contains(out, missingPath) {
		t.Fatalf("a pass after the folder came back logged it again: %s", out)
	}

	// Gone again is a new state change, so it logs once more.
	if err := os.RemoveAll(missingPath); err != nil {
		t.Fatal(err)
	}
	if out := pass(); strings.Count(out, `project="`+missingPath+`" error=the folder does not exist`) != 1 {
		t.Fatalf("folder removed again: want one missing line, got: %s", out)
	}
}

func TestCleanupWorktreeErrorRateLimited(t *testing.T) {
	project := newRepo(t, "project")
	state := seededStateDir(t)
	dir := filepath.Join(state, "worktrees", "w_err_ratelimit")
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/w_err_ratelimit", dir)
	gitIn(t, project, "worktree", "lock", "--reason", "owner hold", dir)
	gitIn(t, project, "merge", "-q", "--ff-only", "agent-net/w_err_ratelimit")

	st, err := openState(state)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()

	clock := time.Now()
	ended := clock.Add(-25 * time.Hour)
	if _, err := st.db.Exec(`INSERT INTO cleanup_worktrees(worker_id,project,path,branch,ended_at) VALUES(?,?,?,?,?)`, "w_err_ratelimit", project, dir, "agent-net/w_err_ratelimit", ended.UnixNano()); err != nil {
		t.Fatal(err)
	}

	nodeID := "node-1"
	projectsResult := protocol.ProjectsResult{
		Projects: []protocol.ProjectView{
			{NodeID: nodeID, Name: "project", Path: project},
		},
	}
	rawProjects, _ := json.Marshal(projectsResult)

	var logs bytes.Buffer
	d := &Daemon{
		cfg: Config{
			NodeID:                 nodeID,
			StateDir:               state,
			testCleanupProcessCWDs: func() ([]string, error) { return nil, nil },
			testGatewayCall: func(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
				if typ == "query.projects" {
					return rawProjects, true, nil
				}
				if typ == protocol.FrameChangeList {
					return json.RawMessage(`{"branch":"agent-net/w_err_ratelimit","changes":[]}`), true, nil
				}
				return nil, false, nil
			},
		},
		st:      st,
		log:     log.New(&logs, "", 0),
		workers: map[string]*worker{},
		testCleanupNow: func() time.Time {
			return clock
		},
	}

	// Pass 1: should log error=
	d.cleanupProjects(context.Background())
	out1 := logs.String()
	if !strings.Contains(out1, `worker.worktree_cleanup path="`+dir+`" error=`) {
		t.Fatalf("pass 1 expected error log for worktree: %s", out1)
	}

	// Pass 2: 2 minutes later (same error, within 24h), should NOT log error=
	logs.Reset()
	clock = clock.Add(2 * time.Minute)
	d.cleanupProjects(context.Background())
	out2 := logs.String()
	if strings.Contains(out2, `worker.worktree_cleanup path="`+dir+`" error=`) {
		t.Fatalf("pass 2 unexpectedly logged worktree error within 24h: %s", out2)
	}

	// Pass 3: 25 hours later, should log error= again
	logs.Reset()
	clock = clock.Add(25 * time.Hour)
	d.cleanupProjects(context.Background())
	out3 := logs.String()
	if !strings.Contains(out3, `worker.worktree_cleanup path="`+dir+`" error=`) {
		t.Fatalf("pass 3 expected error log for worktree after 24h: %s", out3)
	}
}
