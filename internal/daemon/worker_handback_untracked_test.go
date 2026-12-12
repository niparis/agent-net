package daemon

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A complete hand-back names its head and leaves an untracked file. The agy
// worker end saves its tracked changes only: the branch stays at the recorded
// head and the untracked file stays in the worktree.
func TestAgyEndAfterNamedHandbackKeepsHeadAndUntracked(t *testing.T) {
	w, _, wt := leftoverWorker(t)
	w.harness = "agy"
	head := gitHead(t, wt, "HEAD")
	writeFiles(t, wt, map[string]string{"sprite.uid": "uid://c0ffee\n"})
	d := commitTestDaemon(t)
	req := protocol.WorkerHandbackRequest{Report: "The work is commit " + head[:9] + " on feat/x.", Status: protocol.StatusDone}
	if committed := d.commitAtHandback(w, req); committed != "" {
		t.Fatalf("the hand-back committed an untracked file as %s", committed)
	}
	writeFiles(t, wt, map[string]string{"a.txt": "edited\n"})

	got := d.saveAgyWorkerEnd(w, "handback")
	if got.Failed != "" || got.SHA == "" || got.Files != 1 {
		t.Fatalf("the tracked edit was not saved on its own: %+v", got)
	}
	if parent := gitOutT(t, wt, "rev-parse", "HEAD^"); parent != head {
		t.Fatalf("the commit did not sit on the recorded head %s: %s", head, parent)
	}
	if files := gitOutT(t, wt, "show", "--format=", "--name-only", "HEAD"); files != "a.txt" {
		t.Fatalf("committed files: %q", files)
	}
	if st := gitOutT(t, wt, "status", "--porcelain", "--", "sprite.uid"); st != "?? sprite.uid" {
		t.Fatalf("the untracked file changed: %q", st)
	}
}

// A continue after a complete hand-back that named its head saves the tracked
// edit and leaves the untracked file alone: the old branch never moves past
// the head the change recorded for it.
func TestContinueAfterNamedHandbackKeepsHeadAndUntracked(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	old := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "FAKE:edit FAKE:uid FAKE:namedhead FAKE:handback", Isolation: protocol.IsolationWorktree})
	w.waitNotice(t, 1)
	w.workerStopped(t, g, protocol.StopHandback)
	head := gitOutT(t, repo, "rev-parse", old.Branch)
	if st := gitOutT(t, old.Worktree, "status", "--porcelain", "--", "sprite.uid"); st != "?? sprite.uid" {
		t.Fatalf("the hand-back end did not leave the untracked file: %q", st)
	}
	writeFiles(t, old.Worktree, map[string]string{"README.md": "edited\n"})

	if _, err := w.startDefault(protocol.WorkerStartRequest{Continue: old.SessionID, Task: "FAKE:ignore"}); err != nil {
		t.Fatal(err)
	}
	newHead := gitOutT(t, repo, "rev-parse", old.Branch)
	if newHead == head {
		t.Fatal("the continue did not save the tracked edit")
	}
	if files := gitOutT(t, repo, "diff-tree", "--no-commit-id", "--name-only", "-r", newHead); files != "README.md" {
		t.Fatalf("the continue committed %q, want only README.md:\n%s", files, gitOutT(t, repo, "log", "--format=%s", head+".."+newHead))
	}
	if st := gitOutT(t, old.Worktree, "status", "--porcelain", "--", "sprite.uid"); st != "?? sprite.uid" {
		t.Fatalf("the untracked file changed: %q", st)
	}
}
