package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// endedFixture is a project with a bare origin, a daemon with a real state
// database and a fake gateway that answers query.projects and change.list.
// It runs the whole cleanup pass (cleanupProjects) the way the daemon does.
type endedFixture struct {
	t       *testing.T
	d       *Daemon
	repo    string
	peer    string
	state   string
	logs    *bytes.Buffer
	changes map[string][]protocol.ChangeView
}

func newEndedFixture(t *testing.T) *endedFixture {
	t.Helper()
	repo, _, peer := cleanupRemoteRepo(t, "project")
	state := seededStateDir(t)
	st, err := openState(state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.close() })
	f := &endedFixture{t: t, repo: repo, peer: peer, state: state, logs: &bytes.Buffer{}, changes: map[string][]protocol.ChangeView{}}
	f.d = &Daemon{cfg: Config{StateDir: state, NodeID: "n_test"}, st: st, workers: map[string]*worker{}, log: log.New(f.logs, "", 0)}
	f.d.cfg.testGatewayCall = func(_ context.Context, typ string, params any) (json.RawMessage, bool, error) {
		switch typ {
		case "query.projects":
			raw, err := json.Marshal(protocol.ProjectsResult{Projects: []protocol.ProjectView{{Name: "project", NodeID: "n_test", Path: repo}}})
			return raw, true, err
		case protocol.FrameChangeList:
			q := params.(protocol.ChangeListRequest)
			raw, err := json.Marshal(protocol.ChangeListResult{Branch: q.Branch, Changes: f.changes[q.Branch]})
			return raw, true, err
		}
		return nil, false, nil
	}
	return f
}

// endWorker makes a worker worktree and records that its worker ended, through
// the same store call the daemon uses when a worker ends.
func (f *endedFixture) endWorker(id, harness string) string {
	f.t.Helper()
	dir := cleanupAddWorktree(f.t, f.repo, f.state, id)
	row := workerRow{ID: id, Harness: harness, Project: "project", Path: dir, MainPath: f.repo, Worktree: dir,
		Branch: "agent-net/" + id, StartedAt: time.Now(), LastActive: time.Now(), EndedReason: protocol.StopHandback}
	if err := f.d.st.saveWorker(row); err != nil {
		f.t.Fatal(err)
	}
	return dir
}

// pullRequestMerge lands the pushed branch on origin's default branch the way
// GitHub does, with a merge commit or a squash commit. The owner's local
// default branch is not updated, as on a machine nobody pulls on.
func (f *endedFixture) pullRequestMerge(branch string, squash bool) string {
	f.t.Helper()
	gitIn(f.t, f.repo, "push", "-q", "origin", branch)
	gitIn(f.t, f.peer, "fetch", "-q", "origin")
	if squash {
		gitIn(f.t, f.peer, "merge", "-q", "--squash", "origin/"+branch)
		gitIn(f.t, f.peer, "commit", "-q", "-m", "squash "+branch)
	} else {
		gitIn(f.t, f.peer, "merge", "-q", "--no-ff", "-m", "merge "+branch, "origin/"+branch)
	}
	gitIn(f.t, f.peer, "push", "-q", "origin", "main")
	return gitHead(f.t, f.peer, "HEAD")
}

func endedChange(id, state, merged, head string, updated time.Time) protocol.ChangeView {
	return protocol.ChangeView{Change: protocol.Change{ID: id, State: state, MergedCommit: merged, HeadCommit: head, UpdatedAt: updated.Unix()}}
}

func (f *endedFixture) clean() { f.d.cleanupProjects(context.Background()) }

func worktreeListed(t *testing.T, repo, dir string) bool {
	t.Helper()
	out, err := gitOut(context.Background(), repo, "worktree", "list", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	return strings.Contains(out, "worktree "+dir+"\n")
}

// A change that GitHub merged is done, but its merged commit is on origin's
// default branch, not on the local one. The folder must still go.
func TestCleanupChangeMergedOnRemoteOnly(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		squash      bool
	}{
		{"merge commit, merged", protocol.ChangeMerged, false},
		{"merge commit, done", protocol.ChangeDone, false},
		{"squash, done", protocol.ChangeDone, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEndedFixture(t)
			dir := f.endWorker("w_pr", "claude")
			head := cleanupCommit(t, dir, "change", "change")
			merged := f.pullRequestMerge("agent-net/w_pr", tc.squash)
			f.changes["agent-net/w_pr"] = []protocol.ChangeView{endedChange("ch_1", tc.state, merged, head, time.Now())}
			if _, err := gitOut(context.Background(), f.repo, "merge-base", "--is-ancestor", merged, "refs/heads/main"); err == nil {
				t.Fatal("local main already holds the merged commit")
			}
			f.clean()
			cleanupGone(t, dir, "agent-net/w_pr", f.repo)
		})
	}
}

// Untracked files that a clean hand-back left behind do not keep a merged
// worktree for ever: the branch head is the head the change recorded, so the
// work is on the default branch and the files go with the folder.
func TestCleanupMergedChangeRemovesHandbackUntrackedFiles(t *testing.T) {
	f := newEndedFixture(t)
	dir := f.endWorker("w_uid", "claude")
	head := cleanupCommit(t, dir, "change", "change")
	merged := f.pullRequestMerge("agent-net/w_uid", false)
	writeFile(t, dir, "sprite.uid", []byte("uid://c0ffee\n"))
	f.changes["agent-net/w_uid"] = []protocol.ChangeView{endedChange("ch_1", protocol.ChangeMerged, merged, head, time.Now())}
	f.clean()
	cleanupGone(t, dir, "agent-net/w_uid", f.repo)
}

// A merged change says nothing about commits the worker added after the merge.
func TestCleanupMergedChangeKeepsLaterCommits(t *testing.T) {
	f := newEndedFixture(t)
	dir := f.endWorker("w_later", "claude")
	head := cleanupCommit(t, dir, "change", "change")
	merged := f.pullRequestMerge("agent-net/w_later", true)
	cleanupCommit(t, dir, "after", "added after the merge")
	f.changes["agent-net/w_later"] = []protocol.ChangeView{endedChange("ch_1", protocol.ChangeDone, merged, head, time.Now())}
	f.clean()
	cleanupKept(t, dir, "agent-net/w_later", f.repo)
}

// A worker whose branch carried several changes (a closed one, then the one
// that merged) is not an unknown case: the newest closed change decides.
func TestCleanupSeveralClosedChangesOnOneBranch(t *testing.T) {
	now := time.Now()
	t.Run("closed then merged", func(t *testing.T) {
		f := newEndedFixture(t)
		dir := f.endWorker("w_multi", "codex")
		head := cleanupCommit(t, dir, "change", "change")
		merged := f.pullRequestMerge("agent-net/w_multi", false)
		f.changes["agent-net/w_multi"] = []protocol.ChangeView{
			endedChange("ch_old", protocol.ChangeStopped, "", head, now.Add(-48*time.Hour)),
			endedChange("ch_new", protocol.ChangeDone, merged, head, now),
		}
		f.clean()
		cleanupGone(t, dir, "agent-net/w_multi", f.repo)
	})
	t.Run("an open change keeps it", func(t *testing.T) {
		f := newEndedFixture(t)
		dir := f.endWorker("w_multi_open", "codex")
		head := cleanupCommit(t, dir, "change", "change")
		merged := f.pullRequestMerge("agent-net/w_multi_open", false)
		f.changes["agent-net/w_multi_open"] = []protocol.ChangeView{
			endedChange("ch_old", protocol.ChangeOpen, "", head, now.Add(-48*time.Hour)),
			endedChange("ch_new", protocol.ChangeDone, merged, head, now),
		}
		f.clean()
		cleanupKept(t, dir, "agent-net/w_multi_open", f.repo)
	})
}

// Files the worker-end commit never saves (a placeholder, a compiled binary)
// are not work. A text file it would have saved, or a tracked change, is.
func TestCleanupDirtyCheckIgnoresUnsavedLeftovers(t *testing.T) {
	elf := append([]byte("\x7fELF"), make([]byte, 64)...)
	for _, tc := range []struct {
		name  string
		write func(t *testing.T, dir string)
		want  bool // folder removed
	}{
		{"binary build output", func(t *testing.T, dir string) { writeFile(t, dir, "tool", elf) }, true},
		{"sandbox placeholder", func(t *testing.T, dir string) { writeFile(t, dir, ".bashrc", nil) }, true},
		{"sandbox placeholder in a subfolder", func(t *testing.T, dir string) {
			if err := os.MkdirAll(filepath.Join(dir, "sub", ".claude"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, dir, "sub/.claude/agents", nil)
		}, true},
		{"untracked source file", func(t *testing.T, dir string) { writeFile(t, dir, "notes.go", []byte("package x\n")) }, false},
		{"tracked change", func(t *testing.T, dir string) { writeFile(t, dir, "README.md", []byte("edited\n")) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _, _ := cleanupRemoteRepo(t, "project")
			state := t.TempDir()
			dir := cleanupAddWorktree(t, repo, state, "w_dirty")
			tc.write(t, dir)
			cleanupRun(t, state, cleanupCandidate("w_dirty", repo, dir))
			_, err := os.Stat(dir)
			if removed := os.IsNotExist(err); removed != tc.want {
				t.Fatalf("removed=%v want %v (%v)", removed, tc.want, err)
			}
			if tc.want {
				cleanupGoneBranch(t, repo, "agent-net/w_dirty")
			}
		})
	}
}

func writeFile(t *testing.T, dir, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func cleanupGoneBranch(t *testing.T, repo, branch string) {
	t.Helper()
	if _, err := gitOut(context.Background(), repo, "show-ref", "--verify", "refs/heads/"+branch); err == nil {
		t.Fatalf("branch remains: %s", branch)
	}
}

// A worker with no change keeps its folder and its branch while nothing proves
// that its work landed, however old it is and whether or not it was pushed.
func TestCleanupNoChangeKeepsUnmergedWork(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pushed bool
	}{
		{"pushed", true},
		{"not pushed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _, _ := cleanupRemoteRepo(t, "project")
			state := t.TempDir()
			dir := cleanupAddWorktree(t, repo, state, "w_nochange")
			cleanupCommit(t, dir, "change", "change")
			if tc.pushed {
				gitIn(t, repo, "push", "-q", "origin", "agent-net/w_nochange")
			}
			w := cleanupCandidate("w_nochange", repo, dir)
			w.EndedAt = time.Now().Add(-60 * 24 * time.Hour)
			cleanupRun(t, state, w)
			cleanupKept(t, dir, "agent-net/w_nochange", repo)
		})
	}
}

// For every harness: a worker ends, its change reaches done, and the next
// cleanup pass removes its worktree folder. A worker that ended with no change
// and no commits loses its folder on the first pass.
func TestCleanupEndedWorkerEveryHarness(t *testing.T) {
	for _, harness := range []string{"claude", "codex", "opencode", "pi", "agy"} {
		t.Run(harness+" merged on GitHub", func(t *testing.T) {
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			f := newEndedFixture(t)
			id := "w_" + harness + "_done"
			dir := f.endWorker(id, harness)
			head := cleanupCommit(t, dir, "change", "change")
			merged := f.pullRequestMerge("agent-net/"+id, true)
			f.changes["agent-net/"+id] = []protocol.ChangeView{endedChange("ch_1", protocol.ChangeDone, merged, head, time.Now())}
			if !worktreeListed(t, f.repo, dir) {
				t.Fatal("setup: worktree not listed")
			}
			f.clean()
			cleanupGone(t, dir, "agent-net/"+id, f.repo)
			if worktreeListed(t, f.repo, dir) {
				t.Fatal("git worktree list still shows the folder")
			}
		})
		t.Run(harness+" no change, no commits", func(t *testing.T) {
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			f := newEndedFixture(t)
			id := "w_" + harness + "_empty"
			dir := f.endWorker(id, harness)
			f.clean()
			cleanupGone(t, dir, "agent-net/"+id, f.repo)
			if worktreeListed(t, f.repo, dir) {
				t.Fatal("git worktree list still shows the folder")
			}
		})
	}
}

// A cleanup pass in flight when the daemon shuts down stops at the next
// project or worktree. A canceled git command is expected then, not a cleanup
// failure, so it must not add one "context canceled" line per unit.
func TestCleanupStopsAtShutdownWithoutCanceledGitErrors(t *testing.T) {
	f := newEndedFixture(t)
	f.endWorker("w_shutdown", "opencode")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	answer := f.d.cfg.testGatewayCall
	f.d.cfg.testGatewayCall = func(c context.Context, typ string, params any) (json.RawMessage, bool, error) {
		raw, ok, err := answer(c, typ, params)
		if typ == "query.projects" {
			cancel()
		}
		return raw, ok, err
	}
	f.d.cleanupProjects(ctx)
	if got := f.logs.String(); strings.Contains(got, "context canceled") {
		t.Fatalf("a shutdown logged canceled git commands:\n%s", got)
	}
}

func TestStopDuringCleanupFetch(t *testing.T) {
	f := newEndedFixture(t)
	f.endWorker("w_fetch", "opencode")
	bin := t.TempDir()
	t.Setenv("FETCH_READY", filepath.Join(bin, "ready"))
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", realGit)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := `#!/bin/sh
if [ "$3" = fetch ]; then
  (touch "$FETCH_READY"; exec sleep 2) &
  wait
else
  exec "$REAL_GIT" "$@"
fi
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.d.cancel = cancel
	f.d.mcp = newMCPHost(f.d)
	f.d.wg.Go(func() { f.d.cleanupProjects(ctx) })
	eventually(t, "fetch child holds output open", func() bool { _, err := os.Stat(os.Getenv("FETCH_READY")); return err == nil })
	start := time.Now()
	f.d.Stop()
	elapsed := time.Since(start)
	t.Logf("daemon stop took %s", elapsed)
	if elapsed >= 750*time.Millisecond {
		t.Fatalf("stop waited for fetch child: %s", elapsed)
	}
}

// A change that moved from branch A to branch B (via delivery_revisions) frees
// both folders once merged or stopped, and keeps both while open.
func TestCleanupRevisionsAcrossBranches(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name, state string
		merge       bool
		wantGone    bool
	}{
		{"merged", protocol.ChangeMerged, true, true},
		{"stopped", protocol.ChangeStopped, false, true},
		{"open", protocol.ChangeOpen, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEndedFixture(t)
			dirA := f.endWorker("w_rev_a", "claude")
			cleanupCommit(t, dirA, "a", "revision 1")
			if tc.merge {
				writeFile(t, dirA, "leftover.uid", []byte("uid://a\n"))
			}
			dirB := f.endWorker("w_rev_b", "codex")
			headB := cleanupCommit(t, dirB, "b", "revision 2")
			merged := ""
			if tc.merge {
				merged = f.pullRequestMerge("agent-net/w_rev_b", true)
			}
			ch := protocol.ChangeView{Change: protocol.Change{
				ID: "ch_rev", Branch: "agent-net/w_rev_b", State: tc.state,
				MergedCommit: merged, HeadCommit: headB, UpdatedAt: now.Unix(),
			}}
			// The gateway returns ch for both the revision branch A and the current branch B.
			f.changes["agent-net/w_rev_a"] = []protocol.ChangeView{ch}
			f.changes["agent-net/w_rev_b"] = []protocol.ChangeView{ch}
			f.clean()
			if tc.wantGone {
				cleanupGone(t, dirA, "agent-net/w_rev_a", f.repo)
				cleanupGone(t, dirB, "agent-net/w_rev_b", f.repo)
			} else {
				cleanupKept(t, dirA, "agent-net/w_rev_a", f.repo)
				cleanupKept(t, dirB, "agent-net/w_rev_b", f.repo)
			}
		})
	}
}

// A stopped (closed) change frees its worktree and branch even when its commit
// is not on the default branch.
func TestCleanupStoppedChangeFreesFolder(t *testing.T) {
	f := newEndedFixture(t)
	dir := f.endWorker("w_stop_free", "opencode")
	head := cleanupCommit(t, dir, "wip", "unmerged work")
	f.changes["agent-net/w_stop_free"] = []protocol.ChangeView{
		endedChange("ch_stop", protocol.ChangeStopped, "", head, time.Now()),
	}
	f.clean()
	cleanupGone(t, dir, "agent-net/w_stop_free", f.repo)
}

// A merged change whose worktree has a broken git index is still removed, while
// an open change with a broken index stays.
func TestCleanupBrokenIndex(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		indexBytes  []byte
		wantGone    bool
	}{
		{"merged bad signature", protocol.ChangeMerged, bytes.Repeat([]byte("X"), 64), true},
		{"merged truncated", protocol.ChangeMerged, []byte("corrupt"), true},
		{"stopped bad signature", protocol.ChangeStopped, bytes.Repeat([]byte("X"), 64), true},
		{"open bad signature", protocol.ChangeOpen, bytes.Repeat([]byte("X"), 64), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEndedFixture(t)
			id := "w_idx"
			dir := f.endWorker(id, "claude")
			head := cleanupCommit(t, dir, "change", "change")
			merged := ""
			if tc.state == protocol.ChangeMerged {
				merged = f.pullRequestMerge("agent-net/"+id, false)
			}
			f.changes["agent-net/"+id] = []protocol.ChangeView{
				endedChange("ch_idx", tc.state, merged, head, time.Now()),
			}
			idxPath := filepath.Join(f.repo, ".git", "worktrees", id, "index")
			if err := os.WriteFile(idxPath, tc.indexBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			f.clean()
			if tc.wantGone {
				cleanupGone(t, dir, "agent-net/"+id, f.repo)
				if worktreeListed(t, f.repo, dir) {
					t.Fatal("git worktree list still shows the folder")
				}
			} else {
				cleanupKept(t, dir, "agent-net/"+id, f.repo)
			}
		})
	}
}

func TestCleanupSkipsQueryAfterCancel(t *testing.T) {
	f := newEndedFixture(t)
	f.d.cfg.testGatewayCall = func(context.Context, string, any) (json.RawMessage, bool, error) {
		t.Fatal("queried projects after cancel")
		return nil, true, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.d.cleanupProjects(ctx)
}
