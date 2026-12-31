package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

func setDaemonKeepDays(d *Daemon, networkDays int, machineDays *int) {
	vals := []settings.Value{
		{Key: "workers.keep_days", Level: "network", Scope: "network", Value: json.RawMessage(strconv.Itoa(networkDays))},
	}
	if machineDays != nil {
		vals = append(vals, settings.Value{
			Key: "workers.keep_days", Level: "machine", Scope: d.cfg.NodeID, Value: json.RawMessage(strconv.Itoa(*machineDays)),
		})
	}
	snap := settings.Snapshot{Recipe: settings.RecipeHash(), Values: vals}
	d.settingsSnapshot.Store(&snap)
}

// TestResumableWorkerFolderRetention verifies that an ended, resumable worker
// whose branch still exists keeps its folder before N days, loses its folder
// and row after N days (keeping the branch), and running, starting, or recently
// continued workers are never touched regardless of StartedAt.
func TestResumableWorkerFolderRetention(t *testing.T) {
	root := t.TempDir()
	st, err := openState(filepath.Join(root, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	repo := newRepo(t, "shop")
	gitIn(t, repo, "branch", "agent-net/w_expired")
	gitIn(t, repo, "branch", "agent-net/w_recent")
	gitIn(t, repo, "branch", "agent-net/w_continued_recent")
	gitIn(t, repo, "branch", "agent-net/w_running")
	gitIn(t, repo, "branch", "agent-net/w_starting")

	now := time.Now()
	makeDir := func(id string) string {
		dir := filepath.Join(root, "workers", id)
		if err := os.MkdirAll(filepath.Join(dir, "data"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "data", "session"), []byte("data-"+id), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	expiredDir := makeDir("w_expired")
	recentDir := makeDir("w_recent")
	continuedRecentDir := makeDir("w_continued_recent")
	runningDir := makeDir("w_running")
	startingDir := makeDir("w_starting")

	rows := []workerRow{
		{ID: "w_expired", SessionID: "s_expired", Harness: "claude", EndedReason: protocol.StopHandback, Resumable: true, Reported: true,
			StartedAt: now.Add(-10 * 24 * time.Hour), LastActive: now.Add(-8 * 24 * time.Hour),
			MainPath: repo, Worktree: filepath.Join(root, "worktrees", "w_expired"), Branch: "agent-net/w_expired"},
		{ID: "w_recent", SessionID: "s_recent", Harness: "claude", EndedReason: protocol.StopHandback, Resumable: true, Reported: true,
			StartedAt: now.Add(-10 * 24 * time.Hour), LastActive: now.Add(-6 * 24 * time.Hour),
			MainPath: repo, Worktree: filepath.Join(root, "worktrees", "w_recent"), Branch: "agent-net/w_recent"},
		{ID: "w_continued_recent", SessionID: "s_continued_recent", Harness: "claude", EndedReason: protocol.StopHandback, Resumable: true, Reported: true,
			StartedAt: now.Add(-30 * 24 * time.Hour), LastActive: now.Add(-2 * time.Hour),
			MainPath: repo, Worktree: filepath.Join(root, "worktrees", "w_continued_recent"), Branch: "agent-net/w_continued_recent"},
		{ID: "w_running", SessionID: "s_running", Harness: "claude", EndedReason: "", Resumable: false, Reported: false,
			StartedAt: now.Add(-30 * 24 * time.Hour), LastActive: now.Add(-30 * 24 * time.Hour),
			MainPath: repo, Worktree: filepath.Join(root, "worktrees", "w_running"), Branch: "agent-net/w_running"},
		{ID: "w_starting", SessionID: "s_starting", Harness: "claude", EndedReason: "", Resumable: false, Reported: false,
			StartedAt: now.Add(-30 * 24 * time.Hour), LastActive: now.Add(-30 * 24 * time.Hour),
			MainPath: repo, Worktree: filepath.Join(root, "worktrees", "w_starting"), Branch: "agent-net/w_starting"},
	}
	for _, r := range rows {
		if err := st.saveWorker(r); err != nil {
			t.Fatal(err)
		}
	}

	d := &Daemon{
		st:      st,
		log:     log.New(io.Discard, "", 0),
		cfg:     Config{StateDir: root, NodeID: "n_test", Workers: WorkerSettings{MaxAge: 4 * time.Hour}},
		workers: map[string]*worker{"w_running": {id: "w_running"}},
	}

	// Default keep_days is 7.
	d.cleanupWorkerSessions(context.Background())

	if _, err := os.Stat(expiredDir); !os.IsNotExist(err) {
		t.Errorf("expired resumable worker folder survived past 7 days: %v", err)
	}
	if _, err := gitOut(context.Background(), repo, "show-ref", "--verify", "refs/heads/agent-net/w_expired"); err != nil {
		t.Errorf("expired worker branch was deleted: %v", err)
	}
	for name, dir := range map[string]string{
		"recent":           recentDir,
		"continued_recent": continuedRecentDir,
		"running":          runningDir,
		"starting":         startingDir,
	} {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("%s worker folder was wrongly removed: %v", name, err)
		}
	}
}

// TestDirtyWorktreeSavedToSideRefAndRemoved verifies that a dirty worktree past
// N days saves all tracked and untracked non-ignored changes to
// refs/agent-net/leftover/<id> without moving the worker's branch, removes the
// worktree, and keeps the folder if the save fails.
func TestDirtyWorktreeSavedToSideRefAndRemoved(t *testing.T) {
	now := time.Now()
	makeDirty := func(t *testing.T, id string) (project, state, wtPath, branchHead string) {
		t.Helper()
		project = newRepo(t, "project")
		state = seededStateDir(t)
		// Seed tracked files and .gitignore.
		if err := os.WriteFile(filepath.Join(project, "tracked.txt"), []byte("original\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(project, "staged.txt"), []byte("staged-orig\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(project, "deleted.txt"), []byte("bye\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(project, ".gitignore"), []byte("*.ignored\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitIn(t, project, "add", ".")
		gitIn(t, project, "commit", "-q", "-m", "seed files")

		wtPath = filepath.Join(state, "worktrees", id)
		if err := os.MkdirAll(filepath.Dir(wtPath), 0o700); err != nil {
			t.Fatal(err)
		}
		gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/"+id, wtPath)
		branchHead = gitHead(t, project, "refs/heads/agent-net/"+id)

		// Dirty changes: unstaged tracked edit, staged tracked edit, deletion,
		// untracked file in subdir, and ignored file.
		if err := os.WriteFile(filepath.Join(wtPath, "tracked.txt"), []byte("modified\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wtPath, "staged.txt"), []byte("staged-new\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitIn(t, wtPath, "add", "staged.txt")
		if err := os.Remove(filepath.Join(wtPath, "deleted.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wtPath, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wtPath, "sub", "untracked.txt"), []byte("hello untracked\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wtPath, "skip.ignored"), []byte("ignored\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return project, state, wtPath, branchHead
	}

	t.Run("saved_and_removed_past_keep_days", func(t *testing.T) {
		id := "w_dirty_old"
		project, state, wtPath, branchHead := makeDirty(t, id)
		st, err := openState(state)
		if err != nil {
			t.Fatal(err)
		}
		defer st.close()
		ended := now.Add(-8 * 24 * time.Hour)
		if _, err := st.db.Exec(`INSERT INTO cleanup_worktrees(worker_id,project,path,branch,ended_at) VALUES(?,?,?,?,?)`,
			id, project, wtPath, "agent-net/"+id, ended.UnixNano()); err != nil {
			t.Fatal(err)
		}
		var logs bytes.Buffer
		d := &Daemon{
			st:      st,
			log:     log.New(&logs, "", 0),
			workers: map[string]*worker{},
			cfg:     Config{StateDir: state, NodeID: "n_test", testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }},
		}
		cand := cleanupWorktree{ID: id, Project: project, Path: wtPath, Branch: "agent-net/" + id, EndedAt: ended}
		if err := d.cleanupWorktree(context.Background(), cand, now); err != nil {
			t.Fatalf("cleanupWorktree: %v", err)
		}
		if _, err := os.Stat(wtPath); !os.IsNotExist(err) {
			t.Fatalf("dirty worktree past keep_days was kept: %v; log: %s", err, logs.String())
		}
		if got := gitHead(t, project, "refs/heads/agent-net/"+id); got != branchHead {
			t.Fatalf("worker branch moved: got %s, want %s", got, branchHead)
		}
		ref := "refs/agent-net/leftover/" + id
		parent := gitHead(t, project, ref+"^")
		if parent != branchHead {
			t.Fatalf("leftover parent = %s, want %s", parent, branchHead)
		}
		for file, want := range map[string]string{
			"tracked.txt":       "modified",
			"staged.txt":        "staged-new",
			"sub/untracked.txt": "hello untracked",
		} {
			got, err := gitOut(context.Background(), project, "show", ref+":"+file)
			if err != nil || got != want {
				t.Errorf("%s in %s = %q (%v), want %q", file, ref, got, err, want)
			}
		}
		if _, err := gitOut(context.Background(), project, "show", ref+":deleted.txt"); err == nil {
			t.Errorf("deleted.txt should not be present in %s", ref)
		}
		entries, err := st.cleanupWorktrees(project)
		if err != nil || len(entries) != 0 {
			t.Fatalf("cleanup_worktrees row remains: %+v %v", entries, err)
		}
	})

	t.Run("save_failure_keeps_folder", func(t *testing.T) {
		id := "w_dirty_fail"
		project, state, wtPath, branchHead := makeDirty(t, id)
		// Block refs/agent-net/leftover with a regular file so update-ref fails deterministically.
		blockDir := filepath.Join(project, ".git", "refs", "agent-net")
		if err := os.MkdirAll(blockDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(blockDir, "leftover"), []byte("block"), 0o644); err != nil {
			t.Fatal(err)
		}
		st, err := openState(state)
		if err != nil {
			t.Fatal(err)
		}
		defer st.close()
		ended := now.Add(-8 * 24 * time.Hour)
		if _, err := st.db.Exec(`INSERT INTO cleanup_worktrees(worker_id,project,path,branch,ended_at) VALUES(?,?,?,?,?)`,
			id, project, wtPath, "agent-net/"+id, ended.UnixNano()); err != nil {
			t.Fatal(err)
		}
		d := &Daemon{
			st:      st,
			log:     log.New(io.Discard, "", 0),
			workers: map[string]*worker{},
			cfg:     Config{StateDir: state, NodeID: "n_test", testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }},
		}
		cand := cleanupWorktree{ID: id, Project: project, Path: wtPath, Branch: "agent-net/" + id, EndedAt: ended}
		if err := d.cleanupWorktree(context.Background(), cand, now); err == nil {
			t.Fatal("expected error when leftover ref save fails")
		}
		if _, err := os.Stat(wtPath); err != nil {
			t.Fatalf("dirty worktree removed despite save failure: %v", err)
		}
		if got := gitHead(t, project, "refs/heads/agent-net/"+id); got != branchHead {
			t.Fatalf("worker branch moved despite save failure: %s != %s", got, branchHead)
		}
		entries, err := st.cleanupWorktrees(project)
		if err != nil || len(entries) != 1 {
			t.Fatalf("cleanup_worktrees row lost after save failure: %+v %v", entries, err)
		}
	})
}

// TestWorkerCleanupBoundedGitCalls counts git subprocesses spawned by
// retainedWorkerSessionIDs for 1200 ended worker rows in one repository.
func TestWorkerCleanupBoundedGitCalls(t *testing.T) {
	realGit := "git"
	pathDirs := filepath.SplitList(os.Getenv("PATH"))
	for _, dir := range pathDirs {
		cand := filepath.Join(dir, "git")
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			realGit = cand
			break
		}
	}
	root := t.TempDir()
	counterFile := filepath.Join(root, "git.count")
	wrapperDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(wrapperDir, 0o700); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\necho x >> %q\nexec %q \"$@\"\n", counterFile, realGit)
	if err := os.WriteFile(filepath.Join(wrapperDir, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	repo := newRepo(t, "big")
	// Create a few real branches; the remaining rows point at non-existent refs.
	gitIn(t, repo, "branch", "agent-net/w_0000")
	gitIn(t, repo, "branch", "agent-net/w_0500")
	st, err := openState(filepath.Join(root, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	now := time.Now().Add(-24 * time.Hour)
	for i := 0; i < 1200; i++ {
		id := fmt.Sprintf("w_%04d", i)
		r := workerRow{
			ID: id, SessionID: fmt.Sprintf("s_%04d", i), Harness: "claude",
			EndedReason: protocol.StopHandback, Resumable: true, Reported: true,
			StartedAt: now, LastActive: now,
			MainPath: repo, Worktree: filepath.Join(root, "gone", id), Branch: "agent-net/" + id,
		}
		if err := st.saveWorker(r); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", wrapperDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	d := &Daemon{st: st, log: log.New(io.Discard, "", 0), cfg: Config{StateDir: root, NodeID: "n_test"}}

	ids, err := d.retainedWorkerSessionIDs(t.Context())
	if err != nil {
		t.Fatalf("retainedWorkerSessionIDs: %v", err)
	}
	if len(ids) != 2 {
		t.Fatalf("retained = %d (%v), want 2", len(ids), ids)
	}
	data, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatalf("read git count: %v", err)
	}
	calls := len(strings.Split(strings.TrimSpace(string(data)), "\n"))
	t.Logf("retainedWorkerSessionIDs git invocations for 1200 rows: %d", calls)
	if calls > 5 {
		t.Fatalf("retainedWorkerSessionIDs ran %d git processes for 1200 rows in 1 project, want <= 5", calls)
	}
}

func TestWorkerKeepDaysSetting(t *testing.T) {
	def, ok := settings.DefinitionFor("workers.keep_days")
	if !ok {
		t.Fatal("workers.keep_days setting missing")
	}
	if !def.Live || def.Type != "int" {
		t.Fatalf("unexpected definition: %+v", def)
	}
	if _, err := def.Codec(json.RawMessage(`-1`)); err == nil {
		t.Fatal("expected negative workers.keep_days to be rejected")
	}
	if _, err := def.Codec(json.RawMessage(`0`)); err != nil {
		t.Fatalf("expected 0 to be accepted: %v", err)
	}
	var snap settings.Snapshot
	if got := snap.Int("workers.keep_days", settings.Where{Machine: "n1"}); got != 7 {
		t.Fatalf("default workers.keep_days = %d, want 7", got)
	}
	snap = settings.Snapshot{Values: []settings.Value{
		{Key: "workers.keep_days", Level: "network", Scope: "network", Value: json.RawMessage(`10`)},
		{Key: "workers.keep_days", Level: "machine", Scope: "n1", Value: json.RawMessage(`0`)},
	}}
	if got := snap.Int("workers.keep_days", settings.Where{Machine: "n1"}); got != 0 {
		t.Fatalf("machine override workers.keep_days = %d, want 0", got)
	}
	if got := snap.Int("workers.keep_days", settings.Where{Machine: "n2"}); got != 10 {
		t.Fatalf("network workers.keep_days = %d, want 10", got)
	}
}

func TestResumableWorkerFolderRetentionZeroAndEndedAtAndMachineOverride(t *testing.T) {
	root := t.TempDir()
	st, err := openState(filepath.Join(root, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	repo := newRepo(t, "shop")
	gitIn(t, repo, "branch", "agent-net/w_old")
	gitIn(t, repo, "branch", "agent-net/w_recent_end")
	now := time.Now()
	makeDir := func(id string) string {
		dir := filepath.Join(root, "workers", id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "session"), []byte(id), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	oldDir := makeDir("w_old")
	recentEndDir := makeDir("w_recent_end")
	for _, r := range []workerRow{
		{ID: "w_old", SessionID: "s_old", Harness: "claude", EndedReason: protocol.StopHandback, Resumable: true, Reported: true,
			StartedAt: now.Add(-30 * 24 * time.Hour), LastActive: now.Add(-30 * 24 * time.Hour), EndedAt: now.Add(-3 * 24 * time.Hour),
			MainPath: repo, Worktree: filepath.Join(root, "worktrees", "w_old"), Branch: "agent-net/w_old"},
		{ID: "w_recent_end", SessionID: "s_recent_end", Harness: "claude", EndedReason: protocol.StopHandback, Resumable: true, Reported: true,
			StartedAt: now.Add(-30 * 24 * time.Hour), LastActive: now.Add(-30 * 24 * time.Hour), EndedAt: now.Add(-1 * 24 * time.Hour),
			MainPath: repo, Worktree: filepath.Join(root, "worktrees", "w_recent_end"), Branch: "agent-net/w_recent_end"},
	} {
		if err := st.saveWorker(r); err != nil {
			t.Fatal(err)
		}
	}
	d := &Daemon{st: st, log: log.New(io.Discard, "", 0), cfg: Config{StateDir: root, NodeID: "n_test", Workers: WorkerSettings{MaxAge: 4 * time.Hour}}}

	// 0 keeps for ever.
	setDaemonKeepDays(d, 0, nil)
	d.cleanupWorkerSessions(context.Background())
	d.cleanEndedWorkerState(now)
	if _, err := os.Stat(oldDir); err != nil {
		t.Fatalf("keep_days=0 removed old worker folder: %v", err)
	}

	// Per-machine override of 2 days expires w_old (ended 3d ago) but keeps w_recent_end (ended 1d ago, started 30d ago).
	two := 2
	setDaemonKeepDays(d, 7, &two)
	d.cleanupWorkerSessions(context.Background())
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("machine keep_days=2 kept folder ended 3d ago: %v", err)
	}
	if _, err := os.Stat(recentEndDir); err != nil {
		t.Fatalf("machine keep_days=2 removed folder ended 1d ago: %v", err)
	}
}

func TestExpiredWorkerMessageAndContinue(t *testing.T) {
	root := t.TempDir()
	st, err := openState(filepath.Join(root, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	repo := newRepo(t, "shop")
	gitIn(t, repo, "branch", "agent-net/w_exp")
	branchHead := gitHead(t, repo, "refs/heads/agent-net/w_exp")
	dir := filepath.Join(root, "workers", "w_exp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := st.saveWorker(workerRow{
		ID: "w_exp", SessionID: "s_exp", Owner: "s_owner", Harness: "claude",
		EndedReason: protocol.StopHandback, Resumable: true, Reported: true,
		StartedAt: now.Add(-10 * 24 * time.Hour), LastActive: now.Add(-8 * 24 * time.Hour), EndedAt: now.Add(-8 * 24 * time.Hour),
		MainPath: repo, Worktree: filepath.Join(root, "gone", "w_exp"), Branch: "agent-net/w_exp",
	}); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{st: st, log: log.New(io.Discard, "", 0), workers: map[string]*worker{}, cfg: Config{StateDir: root, NodeID: "n_test", Workers: WorkerSettings{MaxAge: 4 * time.Hour}}}
	d.cleanupWorkerSessions(context.Background())

	if got := gitHead(t, repo, "refs/heads/agent-net/w_exp"); got != branchHead {
		t.Fatalf("branch moved or deleted: got %s, want %s", got, branchHead)
	}
	if _, err := d.resumeWorkerSession(context.Background(), "s_exp", "s_owner", false); err == nil || !strings.Contains(err.Error(), "expired") || !strings.Contains(err.Error(), "branch as base") {
		t.Fatalf("resume expired worker error = %v, want plain expired+branch-as-base message", err)
	}
	if _, err := d.continueRecord(context.Background(), "s_exp", "s_owner"); err == nil || !strings.Contains(err.Error(), "expired") || !strings.Contains(err.Error(), "branch as base") {
		t.Fatalf("continue expired worker error = %v, want plain expired+branch-as-base message", err)
	}
}

func TestDirtyWorktreeKeepDaysZeroAndBeforeDeadline(t *testing.T) {
	now := time.Now()
	project := newRepo(t, "project")
	state := seededStateDir(t)
	st, err := openState(state)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()

	dirtyDir := filepath.Join(state, "worktrees", "w_dirty_keep")
	cleanDir := filepath.Join(state, "worktrees", "w_clean_now")
	if err := os.MkdirAll(filepath.Dir(dirtyDir), 0o700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/w_dirty_keep", dirtyDir)
	gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/w_clean_now", cleanDir)
	if err := os.WriteFile(filepath.Join(dirtyDir, "untracked.txt"), []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldEnded := now.Add(-30 * 24 * time.Hour)
	for _, item := range []struct {
		id, path string
	}{
		{"w_dirty_keep", dirtyDir},
		{"w_clean_now", cleanDir},
	} {
		if _, err := st.db.Exec(`INSERT INTO cleanup_worktrees(worker_id,project,path,branch,ended_at) VALUES(?,?,?,?,?)`,
			item.id, project, item.path, "agent-net/"+item.id, oldEnded.UnixNano()); err != nil {
			t.Fatal(err)
		}
	}
	d := &Daemon{
		st:      st,
		log:     log.New(io.Discard, "", 0),
		workers: map[string]*worker{},
		cfg:     Config{StateDir: state, NodeID: "n_test", testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }},
	}
	setDaemonKeepDays(d, 0, nil)
	if err := d.cleanupWorktree(context.Background(), cleanupWorktree{ID: "w_dirty_keep", Project: project, Path: dirtyDir, Branch: "agent-net/w_dirty_keep", EndedAt: oldEnded}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dirtyDir); err != nil {
		t.Fatalf("keep_days=0 removed dirty worktree: %v", err)
	}
	// Clean worktree still goes at once even with keep_days=0.
	if err := d.cleanupWorktree(context.Background(), cleanupWorktree{ID: "w_clean_now", Project: project, Path: cleanDir, Branch: "agent-net/w_clean_now", EndedAt: oldEnded}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cleanDir); !os.IsNotExist(err) {
		t.Fatalf("clean worktree was kept: %v", err)
	}

	// With keep_days=7, a dirty worktree ended 6 days ago stays.
	setDaemonKeepDays(d, 7, nil)
	recentEnded := now.Add(-6 * 24 * time.Hour)
	if _, err := st.db.Exec(`UPDATE cleanup_worktrees SET ended_at=? WHERE worker_id='w_dirty_keep'`, recentEnded.UnixNano()); err != nil {
		t.Fatal(err)
	}
	if err := d.cleanupWorktree(context.Background(), cleanupWorktree{ID: "w_dirty_keep", Project: project, Path: dirtyDir, Branch: "agent-net/w_dirty_keep", EndedAt: recentEnded}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dirtyDir); err != nil {
		t.Fatalf("dirty worktree younger than keep_days was removed: %v", err)
	}
}

func TestInboxRetentionFollowsKeepDays(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	age := func(t *testing.T, path string, d time.Duration) {
		t.Helper()
		if err := os.Chtimes(path, now.Add(-d), now.Add(-d)); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("custom_days_and_proof_30d", func(t *testing.T) {
		state := t.TempDir()
		oldOrd := filepath.Join(state, "inbox", "s_a", "m_old")
		newOrd := filepath.Join(state, "inbox", "s_a", "m_new")
		keptProof := filepath.Join(state, "inbox", "s_a", "m_proof_ok")
		oldProof := filepath.Join(state, "inbox", "s_a", "m_proof_old")
		writeTestFile(t, filepath.Join(oldOrd, "a.txt"), []byte("a"))
		writeTestFile(t, filepath.Join(newOrd, "b.txt"), []byte("b"))
		writeTestFile(t, filepath.Join(keptProof, ".visual-proof"), nil)
		writeTestFile(t, filepath.Join(oldProof, ".visual-proof"), nil)
		age(t, oldOrd, 3*24*time.Hour+time.Minute)
		age(t, newOrd, 2*24*time.Hour)
		age(t, keptProof, 29*24*time.Hour)
		age(t, oldProof, 31*24*time.Hour)

		cleanFileFolders(state, now, nil, 30*24*time.Hour, 3*24*time.Hour)

		for _, gone := range []string{oldOrd, oldProof} {
			if _, err := os.Stat(gone); !os.IsNotExist(err) {
				t.Errorf("%s was kept: %v", gone, err)
			}
		}
		for _, kept := range []string{newOrd, keptProof} {
			if _, err := os.Stat(kept); err != nil {
				t.Errorf("%s was removed: %v", kept, err)
			}
		}
	})

	t.Run("zero_keeps_forever", func(t *testing.T) {
		state := t.TempDir()
		oldOrd := filepath.Join(state, "inbox", "s_a", "m_old")
		oldProof := filepath.Join(state, "inbox", "s_a", "m_proof")
		oldLocal := filepath.Join(state, "files", "local", "l_1")
		oldTail := filepath.Join(state, "files", "taildrop", "t_1")
		oldSnap := filepath.Join(state, "files", "outgoing", "o_1")
		writeTestFile(t, filepath.Join(oldOrd, "a.txt"), []byte("a"))
		writeTestFile(t, filepath.Join(oldProof, ".visual-proof"), nil)
		writeTestFile(t, oldLocal, []byte("local"))
		writeTestFile(t, oldTail, []byte("tail"))
		writeTestFile(t, filepath.Join(oldSnap, "s"), []byte("snap"))
		for _, p := range []string{oldOrd, oldProof, oldLocal, oldTail, oldSnap} {
			age(t, p, 40*24*time.Hour)
		}

		cleanFileFolders(state, now, nil, 30*24*time.Hour, 0)

		for _, kept := range []string{oldOrd, oldProof, oldLocal, oldTail} {
			if _, err := os.Stat(kept); err != nil {
				t.Errorf("%s was removed when keep_days=0: %v", kept, err)
			}
		}
		if _, err := os.Stat(oldSnap); !os.IsNotExist(err) {
			t.Errorf("crash snapshot %s was kept: %v", oldSnap, err)
		}
	})
}

func TestWorkerCleanupDoesNotSpendDeadlineOnRetainedScan(t *testing.T) {
	root := t.TempDir()
	st, err := openState(filepath.Join(root, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	repo := newRepo(t, "big")
	gitIn(t, repo, "branch", "agent-net/w_0001")
	now := time.Now().Add(-24 * time.Hour)
	for i := 0; i < 1200; i++ {
		id := fmt.Sprintf("w_%04d", i)
		if err := st.saveWorker(workerRow{
			ID: id, SessionID: fmt.Sprintf("s_%04d", i), Harness: "claude",
			EndedReason: protocol.StopHandback, Resumable: true, Reported: true,
			StartedAt: now, LastActive: now,
			MainPath: repo, Worktree: filepath.Join(root, "gone", id), Branch: "agent-net/" + id,
		}); err != nil {
			t.Fatal(err)
		}
	}
	adopted := make(chan struct{})
	close(adopted)
	var called bool
	var remaining time.Duration
	d := &Daemon{
		st:      st,
		log:     log.New(io.Discard, "", 0),
		adopted: adopted,
		workers: map[string]*worker{},
		cfg: Config{
			StateDir: root,
			NodeID:   "n_test",
			Workers:  WorkerSettings{MaxAge: 4 * time.Hour},
			testGatewayCall: func(ctx context.Context, typ string, params any) (json.RawMessage, bool, error) {
				if typ == "worker.cleanup" {
					called = true
					if dl, ok := ctx.Deadline(); ok {
						remaining = time.Until(dl)
					}
					return json.RawMessage(`{}`), true, nil
				}
				return nil, false, nil
			},
		},
	}
	d.lk = &link{}
	d.cleanupWorkers(context.Background())
	if !called {
		t.Fatal("worker.cleanup was not called")
	}
	if remaining < 9*time.Second {
		t.Fatalf("worker.cleanup call started with only %s left on its 10s deadline", remaining)
	}
}

// TestDirtyWorktreePreservesEarlierSave checks that a second save after a
// half-finished removal keeps the earlier commit reachable and never loses its
// files.
func TestDirtyWorktreePreservesEarlierSave(t *testing.T) {
	now := time.Now()
	id := "w_dirty_partial"
	project := newRepo(t, "project")
	state := seededStateDir(t)
	wtPath := filepath.Join(state, "worktrees", id)
	if err := os.MkdirAll(filepath.Dir(wtPath), 0o700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/"+id, wtPath)
	branchHead := gitHead(t, project, "refs/heads/agent-net/"+id)

	if err := os.WriteFile(filepath.Join(wtPath, "first.txt"), []byte("first-file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtPath, "second.txt"), []byte("second-file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ref, firstSHA, err := saveDirtyWorktreeRef(context.Background(), project, wtPath, id, "agent-net/"+id)
	if err != nil {
		t.Fatalf("first save: %v", err)
	}
	// Simulate a half-finished `git worktree remove --force`: first.txt is gone.
	if err := os.Remove(filepath.Join(wtPath, "first.txt")); err != nil {
		t.Fatal(err)
	}
	st, err := openState(state)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	ended := now.Add(-8 * 24 * time.Hour)
	if _, err := st.db.Exec(`INSERT INTO cleanup_worktrees(worker_id,project,path,branch,ended_at) VALUES(?,?,?,?,?)`,
		id, project, wtPath, "agent-net/"+id, ended.UnixNano()); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{
		st:      st,
		log:     log.New(io.Discard, "", 0),
		workers: map[string]*worker{},
		cfg:     Config{StateDir: state, NodeID: "n_test", testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }},
	}
	cand := cleanupWorktree{ID: id, Project: project, Path: wtPath, Branch: "agent-net/" + id, EndedAt: ended}
	if err := d.cleanupWorktree(context.Background(), cand, now); err != nil {
		t.Fatalf("cleanupWorktree: %v", err)
	}
	if got := gitHead(t, project, "refs/heads/agent-net/"+id); got != branchHead {
		t.Fatalf("worker branch moved: %s != %s", got, branchHead)
	}
	// The earlier commit must still be an ancestor of the ref, and first.txt must
	// be readable from the ref's history.
	if _, err := gitOut(context.Background(), project, "merge-base", "--is-ancestor", firstSHA, ref); err != nil {
		t.Fatalf("earlier save commit %s is no longer reachable from %s: %v", firstSHA, ref, err)
	}
	if got, err := gitOut(context.Background(), project, "show", firstSHA+":first.txt"); err != nil || got != "first-file" {
		t.Fatalf("first.txt lost from earlier save: %q (%v)", got, err)
	}
	if got, err := gitOut(context.Background(), project, "show", ref+":second.txt"); err != nil || got != "second-file" {
		t.Fatalf("second.txt missing from latest ref: %q (%v)", got, err)
	}
}

// TestDirtyWorktreeKeepsNestedRepoAndDirtySubmodule ensures a nested git repo
// or a submodule with uncommitted changes or extra commits is never deleted.
func TestDirtyWorktreeKeepsNestedRepoAndDirtySubmodule(t *testing.T) {
	now := time.Now()
	ended := now.Add(-8 * 24 * time.Hour)

	t.Run("nested_git_repo", func(t *testing.T) {
		id := "w_nested_repo"
		project := newRepo(t, "project")
		state := seededStateDir(t)
		wtPath := filepath.Join(state, "worktrees", id)
		if err := os.MkdirAll(filepath.Dir(wtPath), 0o700); err != nil {
			t.Fatal(err)
		}
		gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/"+id, wtPath)
		nested := filepath.Join(wtPath, "nested")
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatal(err)
		}
		gitIn(t, nested, "init", "-q")
		gitIn(t, nested, "config", "user.email", "test@example.com")
		gitIn(t, nested, "config", "user.name", "Test")
		if err := os.WriteFile(filepath.Join(nested, "inner.txt"), []byte("precious\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitIn(t, nested, "add", "inner.txt")
		gitIn(t, nested, "commit", "-q", "-m", "inner commit")

		st, err := openState(state)
		if err != nil {
			t.Fatal(err)
		}
		defer st.close()
		if _, err := st.db.Exec(`INSERT INTO cleanup_worktrees(worker_id,project,path,branch,ended_at) VALUES(?,?,?,?,?)`,
			id, project, wtPath, "agent-net/"+id, ended.UnixNano()); err != nil {
			t.Fatal(err)
		}
		var logs bytes.Buffer
		d := &Daemon{
			st:      st,
			log:     log.New(&logs, "", 0),
			workers: map[string]*worker{},
			cfg:     Config{StateDir: state, NodeID: "n_test", testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }},
		}
		cand := cleanupWorktree{ID: id, Project: project, Path: wtPath, Branch: "agent-net/" + id, EndedAt: ended}
		_ = d.cleanupWorktree(context.Background(), cand, now)
		if _, err := os.Stat(filepath.Join(nested, "inner.txt")); err != nil {
			t.Fatalf("worktree with nested git repo was deleted: %v", err)
		}
		if logs.Len() == 0 {
			t.Fatalf("expected log line for kept nested git repo")
		}
		logs.Reset()
		_ = d.cleanupWorktree(context.Background(), cand, now.Add(time.Hour))
		if logs.Len() != 0 {
			t.Fatalf("expected once-a-day rate limit on kept log, got: %s", logs.String())
		}
	})

	t.Run("submodule_uncommitted_and_extra_commit", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(t *testing.T, sub string)
		}{
			{
				name: "uncommitted",
				mutate: func(t *testing.T, sub string) {
					if err := os.WriteFile(filepath.Join(sub, "dirty.txt"), []byte("uncommitted\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name: "extra_commit",
				mutate: func(t *testing.T, sub string) {
					if err := os.WriteFile(filepath.Join(sub, "extra.txt"), []byte("commit\n"), 0o644); err != nil {
						t.Fatal(err)
					}
					gitIn(t, sub, "add", "extra.txt")
					gitIn(t, sub, "commit", "-q", "-m", "local submodule commit")
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				id := "w_sub_" + tc.name
				subSrc := newRepo(t, "subsrc")
				project := newRepo(t, "project")
				gitIn(t, project, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subSrc, "sub")
				gitIn(t, project, "commit", "-q", "-m", "add submodule")

				state := seededStateDir(t)
				wtPath := filepath.Join(state, "worktrees", id)
				if err := os.MkdirAll(filepath.Dir(wtPath), 0o700); err != nil {
					t.Fatal(err)
				}
				gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/"+id, wtPath)
				gitIn(t, wtPath, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "-q")
				tc.mutate(t, filepath.Join(wtPath, "sub"))

				st, err := openState(state)
				if err != nil {
					t.Fatal(err)
				}
				defer st.close()
				if _, err := st.db.Exec(`INSERT INTO cleanup_worktrees(worker_id,project,path,branch,ended_at) VALUES(?,?,?,?,?)`,
					id, project, wtPath, "agent-net/"+id, ended.UnixNano()); err != nil {
					t.Fatal(err)
				}
				var logs bytes.Buffer
				d := &Daemon{
					st:      st,
					log:     log.New(&logs, "", 0),
					workers: map[string]*worker{},
					cfg:     Config{StateDir: state, NodeID: "n_test", testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }},
				}
				cand := cleanupWorktree{ID: id, Project: project, Path: wtPath, Branch: "agent-net/" + id, EndedAt: ended}
				_ = d.cleanupWorktree(context.Background(), cand, now)
				if _, err := os.Stat(wtPath); err != nil {
					t.Fatalf("worktree with %s submodule was deleted: %v", tc.name, err)
				}
				if logs.Len() == 0 {
					t.Fatalf("expected log line for kept %s submodule", tc.name)
				}
			})
		}
	})
}

// TestDirtyWorktreeUnreadableFolder checks that an unreadable folder is made
// readable before saving so its files reach the leftover ref, and that a folder
// that still cannot be read refuses to save and keeps the worktree.
func TestDirtyWorktreeUnreadableFolder(t *testing.T) {
	now := time.Now()
	ended := now.Add(-8 * 24 * time.Hour)

	t.Run("made_readable_and_saved", func(t *testing.T) {
		id := "w_unreadable_fix"
		project := newRepo(t, "project")
		state := seededStateDir(t)
		wtPath := filepath.Join(state, "worktrees", id)
		if err := os.MkdirAll(filepath.Dir(wtPath), 0o700); err != nil {
			t.Fatal(err)
		}
		gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/"+id, wtPath)
		lockedDir := filepath.Join(wtPath, "secretdir")
		if err := os.MkdirAll(lockedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(lockedDir, "hidden.txt"), []byte("must-be-saved\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(lockedDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o700) })

		st, err := openState(state)
		if err != nil {
			t.Fatal(err)
		}
		defer st.close()
		if _, err := st.db.Exec(`INSERT INTO cleanup_worktrees(worker_id,project,path,branch,ended_at) VALUES(?,?,?,?,?)`,
			id, project, wtPath, "agent-net/"+id, ended.UnixNano()); err != nil {
			t.Fatal(err)
		}
		d := &Daemon{
			st:      st,
			log:     log.New(io.Discard, "", 0),
			workers: map[string]*worker{},
			cfg:     Config{StateDir: state, NodeID: "n_test", testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }},
		}
		cand := cleanupWorktree{ID: id, Project: project, Path: wtPath, Branch: "agent-net/" + id, EndedAt: ended}
		if err := d.cleanupWorktree(context.Background(), cand, now); err != nil {
			t.Fatalf("cleanupWorktree: %v", err)
		}
		if _, err := os.Stat(wtPath); !os.IsNotExist(err) {
			t.Fatalf("worktree was not removed: %v", err)
		}
		ref := "refs/agent-net/leftover/" + id
		got, err := gitOut(context.Background(), project, "show", ref+":secretdir/hidden.txt")
		if err != nil || got != "must-be-saved" {
			t.Fatalf("file in unreadable folder was not saved to %s: %q (%v)", ref, got, err)
		}
	})

	t.Run("still_unreadable_refused", func(t *testing.T) {
		id := "w_unreadable_stay"
		project := newRepo(t, "project")
		state := seededStateDir(t)
		wtPath := filepath.Join(state, "worktrees", id)
		if err := os.MkdirAll(filepath.Dir(wtPath), 0o700); err != nil {
			t.Fatal(err)
		}
		gitIn(t, project, "worktree", "add", "-q", "-b", "agent-net/"+id, wtPath)
		lockedDir := filepath.Join(wtPath, "lockeddir")
		if err := os.MkdirAll(lockedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(lockedDir, "keep.txt"), []byte("stay\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(lockedDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o700) })

		if _, _, err := saveDirtyWorktreeRef(context.Background(), project, wtPath, id, "agent-net/"+id); err == nil {
			t.Fatal("saveDirtyWorktreeRef succeeded despite unreadable directory")
		}
	})
}

// offBranchWorktree makes the worktree of an ended worker whose HEAD left the
// worker's branch: on another branch, or detached with a commit that no branch
// reaches. It returns the daemon, the recorded row, the worker branch's head and
// the commit made off that branch.
func offBranchWorktree(t *testing.T, id, mode string, ended time.Time) (d *Daemon, w cleanupWorktree, own, extra string) {
	t.Helper()
	project := newRepo(t, "project")
	state := seededStateDir(t)
	st, err := openState(state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.close() })
	dir := filepath.Join(state, "worktrees", id)
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	branch := "agent-net/" + id
	gitIn(t, project, "worktree", "add", "-q", "-b", branch, dir)
	own = cleanupCommit(t, dir, "own", "on the worker branch")
	if mode == "detached" {
		gitIn(t, dir, "checkout", "-q", "--detach")
	} else {
		gitIn(t, dir, "checkout", "-q", "-b", "other")
	}
	extra = cleanupCommit(t, dir, "extra", "off the worker branch")
	if _, err := st.db.Exec(`INSERT INTO cleanup_worktrees(worker_id,project,path,branch,ended_at) VALUES(?,?,?,?,?)`,
		id, project, dir, branch, ended.UnixNano()); err != nil {
		t.Fatal(err)
	}
	d = &Daemon{
		st:      st,
		log:     log.New(io.Discard, "", 0),
		workers: map[string]*worker{},
		cfg:     Config{StateDir: state, NodeID: "n_test", testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }},
	}
	return d, cleanupWorktree{ID: id, Project: project, Path: dir, Branch: branch, EndedAt: ended}, own, extra
}

func TestOffBranchWorktreeExpires(t *testing.T) {
	now := time.Now()
	for _, mode := range []string{"other", "detached"} {
		for _, dirty := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s_dirty_%v", mode, dirty), func(t *testing.T) {
				d, w, own, extra := offBranchWorktree(t, "w_off", mode, now.Add(-8*24*time.Hour))
				if dirty {
					if err := os.WriteFile(filepath.Join(w.Path, "untracked.txt"), []byte("uncommitted"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if err := d.cleanupWorktree(context.Background(), w, now); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(w.Path); !os.IsNotExist(err) {
					t.Fatalf("worktree remains: %v", err)
				}
				if got := gitHead(t, w.Project, "refs/heads/"+w.Branch); got != own {
					t.Fatalf("worker branch = %s, want %s", got, own)
				}
				if mode == "other" {
					if got := gitHead(t, w.Project, "refs/heads/other"); got != extra {
						t.Fatalf("other branch = %s, want %s", got, extra)
					}
				}
				ref := leftoverRefPrefix + w.ID
				if mode == "other" && !dirty {
					if _, err := gitOut(context.Background(), w.Project, "rev-parse", "--verify", "--quiet", ref); err == nil {
						t.Fatal("a clean worktree on a branch needs no leftover ref")
					}
				} else {
					if got := gitHead(t, w.Project, ref+"^"); got != extra {
						t.Fatalf("leftover parent = %s, want %s", got, extra)
					}
				}
				if dirty {
					if got := gitOutT(t, w.Project, "show", ref+":untracked.txt"); got != "uncommitted" {
						t.Fatalf("saved file = %q", got)
					}
				}
				if rows, err := d.st.cleanupWorktrees(w.Project); err != nil || len(rows) != 0 {
					t.Fatalf("row remains: %+v %v", rows, err)
				}
			})
		}
	}
	t.Run("worker_branch_deleted", func(t *testing.T) {
		d, w, _, _ := offBranchWorktree(t, "w_off", "other", now.Add(-8*24*time.Hour))
		gitIn(t, w.Project, "branch", "-q", "-D", w.Branch)
		if err := d.cleanupWorktree(context.Background(), w, now); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(w.Path); !os.IsNotExist(err) {
			t.Fatalf("worktree remains: %v", err)
		}
	})
}

func TestOffBranchWorktreeKept(t *testing.T) {
	now := time.Now()
	for _, mode := range []string{"other", "detached"} {
		for _, kind := range []string{"young", "keep_forever", "live", "process", "locked", "locked_dirty"} {
			t.Run(mode+"_"+kind, func(t *testing.T) {
				ended := now.Add(-30 * 24 * time.Hour)
				if kind == "young" {
					ended = now.Add(-6 * 24 * time.Hour)
				}
				d, w, _, _ := offBranchWorktree(t, "w_off", mode, ended)
				switch kind {
				case "keep_forever":
					setDaemonKeepDays(d, 0, nil)
				case "live":
					d.workers[w.ID] = &worker{id: w.ID}
				case "process":
					d.cfg.testCleanupProcessCWDs = func() ([]string, error) { return []string{w.Path}, nil }
				case "locked_dirty":
					if err := os.WriteFile(filepath.Join(w.Path, "untracked.txt"), []byte("uncommitted"), 0o644); err != nil {
						t.Fatal(err)
					}
					gitIn(t, w.Project, "worktree", "lock", w.Path)
				case "locked":
					gitIn(t, w.Project, "worktree", "lock", w.Path)
				}
				// git refuses to remove a locked clean worktree, and says so.
				if err := d.cleanupWorktree(context.Background(), w, now); err != nil && kind != "locked" {
					t.Fatal(err)
				}
				if _, err := os.Stat(w.Path); err != nil {
					t.Fatalf("worktree removed: %v", err)
				}
			})
		}
	}
}

func TestOffBranchWorktreeWithoutRecordExpires(t *testing.T) {
	now := time.Now()
	for _, mode := range []string{"other", "detached"} {
		t.Run(mode, func(t *testing.T) {
			d, w, _, _ := offBranchWorktree(t, "w_off", mode, now)
			if _, err := d.st.db.Exec(`DELETE FROM cleanup_worktrees`); err != nil {
				t.Fatal(err)
			}
			d.workers[w.ID] = &worker{id: w.ID}
			if err := d.observeLegacyWorktrees(context.Background(), w.Project, now); err != nil {
				t.Fatal(err)
			}
			if rows, err := d.st.cleanupWorktrees(w.Project); err != nil || len(rows) != 0 {
				t.Fatalf("active worker recorded: %+v %v", rows, err)
			}
			delete(d.workers, w.ID)
			if err := d.observeLegacyWorktrees(context.Background(), w.Project, now); err != nil {
				t.Fatal(err)
			}
			rows, err := d.st.cleanupWorktrees(w.Project)
			if err != nil || len(rows) != 1 || rows[0].Branch != w.Branch || !rows[0].EndedAt.Equal(time.Unix(0, now.UnixNano())) {
				t.Fatalf("recorded: %+v %v", rows, err)
			}
			if err := d.cleanupWorktree(context.Background(), rows[0], now.Add(6*24*time.Hour)); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(w.Path); err != nil {
				t.Fatalf("removed before keep_days: %v", err)
			}
			if err := d.cleanupWorktree(context.Background(), rows[0], now.Add(8*24*time.Hour)); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(w.Path); !os.IsNotExist(err) {
				t.Fatalf("worktree remains: %v", err)
			}
		})
	}
}

// cutOffWorktree makes the worktree of a worker whose checkout was cut off:
// most tracked files missing, a few untracked files and git's lock still on it.
func cutOffWorktree(t *testing.T, lockReason string, lockAge time.Duration, now time.Time) (*Daemon, cleanupWorktree, *bytes.Buffer) {
	t.Helper()
	const id = "w_cut_off"
	project := newRepo(t, "project")
	for i := range 20 {
		if err := os.WriteFile(filepath.Join(project, fmt.Sprintf("tracked%02d.txt", i)), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, project, "add", ".")
	gitIn(t, project, "commit", "-q", "-m", "seed files")
	state := seededStateDir(t)
	st, err := openState(state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.close() })
	dir := filepath.Join(state, "worktrees", id)
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	branch := "agent-net/" + id
	gitIn(t, project, "worktree", "add", "-q", "-b", branch, dir)
	for i := 1; i < 20; i++ {
		if err := os.Remove(filepath.Join(dir, fmt.Sprintf("tracked%02d.txt", i))); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 3 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("untracked%d.txt", i)), []byte("half done"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, project, "worktree", "lock", "--reason", lockReason, dir)
	locked := now.Add(-lockAge)
	if err := os.Chtimes(filepath.Join(project, ".git", "worktrees", id, "locked"), locked, locked); err != nil {
		t.Fatal(err)
	}
	ended := now.Add(-9 * 24 * time.Hour)
	if _, err := st.db.Exec(`INSERT INTO cleanup_worktrees(worker_id,project,path,branch,ended_at) VALUES(?,?,?,?,?)`,
		id, project, dir, branch, ended.UnixNano()); err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	d := &Daemon{
		st:      st,
		log:     log.New(logs, "", 0),
		workers: map[string]*worker{},
		cfg:     Config{StateDir: state, NodeID: "n_test", testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }},
	}
	return d, cleanupWorktree{ID: id, Project: project, Path: dir, Branch: branch, EndedAt: ended}, logs
}

// TestCutOffWorktreeWithStaleInitLockExpires: git's own lock from a cut off
// `worktree add` does not keep a dirty worktree past keep_days for ever.
func TestCutOffWorktreeWithStaleInitLockExpires(t *testing.T) {
	now := time.Now()
	d, w, logs := cutOffWorktree(t, "initializing", 2*time.Hour, now)
	if err := d.cleanupWorktree(context.Background(), w, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(w.Path); !os.IsNotExist(err) {
		t.Fatalf("worktree remains: %v; log: %s", err, logs.String())
	}
	if got := gitOutT(t, w.Project, "show", leftoverRefPrefix+w.ID+":untracked2.txt"); got != "half done" {
		t.Fatalf("saved file = %q", got)
	}
	if rows, err := d.st.cleanupWorktrees(w.Project); err != nil || len(rows) != 0 {
		t.Fatalf("row remains: %+v %v", rows, err)
	}
}

// TestExpiredWorktreeKeptLogsReason: a worktree past keep_days that stays says
// why, at most once a day.
func TestExpiredWorktreeKeptLogsReason(t *testing.T) {
	for _, tc := range []struct {
		name, lock string
		lockAge    time.Duration
		keep       func(d *Daemon, w cleanupWorktree)
		reason     string
	}{
		{name: "young_init_lock", lock: "initializing", lockAge: time.Minute, reason: "locked: initializing"},
		{name: "other_lock", lock: "on a usb disk", lockAge: 48 * time.Hour, reason: "locked: on a usb disk"},
		{name: "process", lock: "initializing", lockAge: 2 * time.Hour, reason: "a process is inside",
			keep: func(d *Daemon, w cleanupWorktree) {
				d.cfg.testCleanupProcessCWDs = func() ([]string, error) { return []string{w.Path}, nil }
			}},
		{name: "live_worker", lock: "initializing", lockAge: 2 * time.Hour, reason: "in use by a live worker",
			keep: func(d *Daemon, w cleanupWorktree) { d.workers[w.ID] = &worker{id: w.ID} }},
		{name: "live_session", lock: "initializing", lockAge: 2 * time.Hour, reason: "in use by a live worker",
			keep: func(d *Daemon, w cleanupWorktree) {
				d.sessions = map[string]*localSession{"s_1": {info: protocol.SessionInfo{Cwd: w.Path}}}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			d, w, logs := cutOffWorktree(t, tc.lock, tc.lockAge, now)
			if tc.keep != nil {
				tc.keep(d, w)
			}
			want := fmt.Sprintf("worker.worktree_cleanup path=%q kept=true reason=%q\n", w.Path, tc.reason)
			pass := func(at time.Time, lines int) {
				t.Helper()
				if err := d.cleanupWorktree(context.Background(), w, at); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(w.Path); err != nil {
					t.Fatalf("worktree removed: %v", err)
				}
				if got := logs.String(); got != strings.Repeat(want, lines) {
					t.Fatalf("log = %q, want %d x %q", got, lines, want)
				}
			}
			// A young lock must stay young on the later passes.
			pass(now, 1)
			pass(now.Add(10*time.Minute), 1)
			if tc.name != "young_init_lock" {
				pass(now.Add(25*time.Hour), 2)
			}
		})
	}
}
