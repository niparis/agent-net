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
	f.d = &Daemon{cfg: Config{StateDir: state, NodeID: "n_test", testCleanupProcessCWDs: func() ([]string, error) { return nil, nil }}, st: st, workers: map[string]*worker{}, log: log.New(f.logs, "", 0)}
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

func writeFile(t *testing.T, dir, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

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

// An unreadable index cannot prove the worktree clean.
func TestCleanupBrokenIndex(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		indexBytes  []byte
		wantGone    bool
	}{
		{"merged bad signature", protocol.ChangeMerged, bytes.Repeat([]byte("X"), 64), false},
		{"merged truncated", protocol.ChangeMerged, []byte("corrupt"), false},
		{"stopped bad signature", protocol.ChangeStopped, bytes.Repeat([]byte("X"), 64), false},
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
