package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A worker started from the branch of another open change hands its work back
// as a change of its own. That change keeps its revision, head, title and
// accept: only a continue moves an existing change on.
func TestHandbackOnAnotherOpenChangeBranchIsAnotherChange(t *testing.T) {
	c, g, repo := deliveryHandbackNode(t, nil)
	caller, callerID := deliveryCaller(t, c)
	first := startDeliveryWorker(t, c, caller, callerID, protocol.WorkerStartRequest{Model: "sonnet", Project: "shop", Harness: "claude",
		Title: "Add the dirty file", Task: "FAKE:dirty FAKE:handback", Isolation: protocol.IsolationWorktree, AutoContinue: autoContinueOff()})
	handbackNotice(t, c, callerID, first.SessionID)
	before := findChanges(t, caller, protocol.ChangesFindArgs{Project: "shop"})
	if len(before.Items) != 1 {
		t.Fatalf("the first worker recorded %d changes: %+v", len(before.Items), before.Items)
	}
	ch := before.Items[0].Change
	headA := gitOutT(t, repo, "rev-parse", first.Branch)
	if ch.HeadCommit != headA {
		t.Fatalf("the change head %s is not the branch head %s", ch.HeadCommit, headA)
	}
	reportStep(t, caller, protocol.StepReportArgs{Change: ch.ID, StepRef: protocol.StepRef{Step: protocol.StepAccept},
		Result: protocol.StepResultPass, Commit: headA, Note: "read the diff"})
	eventually(t, "the first worker ended", func() bool { return c.d.workerCount() == 0 })

	// Another worker starts on that change's branch, as a caller does to build
	// on work that is still open.
	build := startDeliveryWorker(t, c, caller, callerID, protocol.WorkerStartRequest{Model: "sonnet", Project: "shop", Harness: "claude",
		Title: "Build on the first shape", Task: "FAKE:edit FAKE:handback", Isolation: protocol.IsolationWorktree, Base: first.Branch, AutoContinue: autoContinueOff()})
	n := handbackNotice(t, c, callerID, build.SessionID)
	headB := gitOutT(t, repo, "rev-parse", build.Branch)

	all := findChanges(t, caller, protocol.ChangesFindArgs{Project: "shop", State: protocol.ChangeListAny})
	if len(all.Items) != 2 {
		t.Fatalf("the start on %s recorded %d changes, want its own: %+v", first.Branch, len(all.Items), all.Items)
	}
	y := changeOnBranch(t, caller, build.Branch)
	if y.ID == ch.ID || y.Revision != 1 || y.HeadCommit != headB || !strings.Contains(n.Body, "\nchange: "+y.ID) {
		t.Errorf("the hand-back on the other branch: change %+v\n%s", y, n.Body)
	}
	kept, err := g.gw.Store().GetChange(ch.ID)
	if err != nil || kept.Change.Branch != first.Branch || kept.Change.HeadCommit != headA || kept.Change.Revision != 1 ||
		kept.Change.Title != "Add the dirty file" {
		t.Errorf("the first change moved: %+v %v", kept.Change, err)
	}
	if len(kept.Evidence) != 1 || kept.Evidence[0].Step != protocol.StepAccept || kept.Evidence[0].Commit != headA {
		t.Errorf("the first change lost its accept: %+v", kept.Evidence)
	}
}

// A worker starts from origin/main while the local main is behind. Its
// hand-back measures the work from the merge-base with origin/main, so files
// that only the newer default branch has do not count as its own.
func TestHandbackDiffUsesTheNewerDefaultBranch(t *testing.T) {
	t.Parallel()
	n, f := startDeliveryNode(t)
	f.answer(protocol.FrameDeliveryNeedsPush, func(json.RawMessage) (any, error) {
		return protocol.DeliveryNeedsPushResult{}, nil
	})
	repo := newRepo(t, "demo")

	// Another person's work lands on origin/main; local main does not move.
	gitIn(t, repo, "checkout", "-q", "-b", "upstream")
	if err := os.WriteFile(filepath.Join(repo, "other.txt"), []byte("another change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	other := "package demo\n\nimport \"testing\"\n\nfunc TestOther(t *testing.T) {}\n"
	if err := os.WriteFile(filepath.Join(repo, "other_test.go"), []byte(other), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", "other.txt", "other_test.go")
	gitIn(t, repo, "commit", "-q", "-m", "other people's work")
	upstream := gitHead(t, repo, "upstream")
	gitIn(t, repo, "update-ref", "refs/remotes/origin/main", upstream)
	gitIn(t, repo, "checkout", "-q", "main")
	gitIn(t, repo, "branch", "-q", "-D", "upstream")

	// The worker starts from origin/main, so its branch holds that work.
	wt := filepath.Join(filepath.Dir(repo), "demo-worker")
	gitIn(t, repo, "worktree", "add", "-q", "-b", "feat/x", wt, upstream)
	fix := "package demo\n\nimport \"testing\"\n\nfunc TestFix(t *testing.T) {}\n"
	if err := os.WriteFile(filepath.Join(wt, "fix_test.go"), []byte(fix), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, wt, "add", "fix_test.go")
	gitIn(t, wt, "commit", "-q", "-m", "the fix")

	w := &worker{id: "w_origin", worktree: wt, branch: "feat/x", base: upstream, owner: "s_owner", sessionID: "s_worker", project: "demo", difficultyUsed: "normal"}
	id, problem := n.d.recordHandbackChange(context.Background(), w, nil)
	if id == "" || problem != "" {
		t.Fatalf("id=%q problem=%q", id, problem)
	}
	frames := f.frames(protocol.FrameChangeSubmit)
	var q protocol.ChangeSubmitRequest
	if len(frames) != 1 || json.Unmarshal(frames[0], &q) != nil {
		t.Fatalf("change.submit frames: %s", frames)
	}
	if q.BaseCommit != upstream {
		t.Errorf("the change base is %s, want the origin/main merge-base %s", q.BaseCommit, upstream)
	}
	if strings.Contains(q.DiffStat, "other.txt") || !strings.Contains(q.DiffStat, "fix_test.go") {
		t.Errorf("the change diff stat counts the newer origin/main:\n%s", q.DiffStat)
	}
	// The hand-back notice's diff stat reads the same base.
	if stat, _ := n.d.worktreeFacts(w); strings.Contains(stat, "other.txt") || !strings.Contains(stat, "fix_test.go") {
		t.Errorf("the notice's diff stat counts the newer origin/main:\n%s", stat)
	}
}

// A worker that rebased onto a newer main reports only its own commits: the
// diff stat and the signals come from the merge-base of its head with main,
// not from the start commit it rebased away from.
func TestHandbackDiffIgnoresCommitsFromANewerMain(t *testing.T) {
	t.Parallel()
	n, f := startDeliveryNode(t)
	f.answer(protocol.FrameDeliveryNeedsPush, func(json.RawMessage) (any, error) {
		return protocol.DeliveryNeedsPushResult{}, nil
	})
	repo, wt := deliveryWorktree(t)
	start := gitHead(t, wt, "HEAD")

	// Other people's work lands on main: a large change and a test that sleeps,
	// the shapes the quality signals call out.
	big := strings.Repeat("a line of another change\n", 700)
	if err := os.WriteFile(filepath.Join(repo, "other.txt"), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	other := "package demo\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nfunc TestOther(t *testing.T) {\n\ttime.Sleep(10 * time.Millisecond)\n}\n"
	if err := os.WriteFile(filepath.Join(repo, "other_test.go"), []byte(other), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", "other.txt", "other_test.go")
	gitIn(t, repo, "commit", "-q", "-m", "other people's work")

	// The worker rebases onto the newer main, then makes its own small fix.
	gitIn(t, wt, "rebase", "-q", "main")
	fix := "package demo\n\nimport \"testing\"\n\nfunc TestFix(t *testing.T) {\n\tif 1 != 1 {\n\t\tt.Fatal(\"one\")\n\t}\n}\n"
	if err := os.WriteFile(filepath.Join(wt, "fix_test.go"), []byte(fix), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, wt, "add", "fix_test.go")
	gitIn(t, wt, "commit", "-q", "-m", "the fix")

	w := &worker{id: "w_rebased", worktree: wt, branch: "feat/x", base: start, owner: "s_owner", sessionID: "s_worker", project: "demo", difficultyUsed: "normal"}
	id, problem := n.d.recordHandbackChange(context.Background(), w, nil)
	if id == "" || problem != "" {
		t.Fatalf("id=%q problem=%q", id, problem)
	}
	frames := f.frames(protocol.FrameChangeSubmit)
	var q protocol.ChangeSubmitRequest
	if len(frames) != 1 || json.Unmarshal(frames[0], &q) != nil {
		t.Fatalf("change.submit frames: %s", frames)
	}
	if strings.Contains(q.DiffStat, "other.txt") || !strings.Contains(q.DiffStat, "fix_test.go") {
		t.Errorf("diff stat counts the newer main:\n%s", q.DiffStat)
	}
	// The notice's "changes (git diff --stat)" reads the same base.
	if stat, _ := n.d.worktreeFacts(w); strings.Contains(stat, "other.txt") || !strings.Contains(stat, "fix_test.go") {
		t.Errorf("the notice's diff stat counts the newer main:\n%s", stat)
	}
}
