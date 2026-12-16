package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/repoinfo"
)

// fakeDeliveryGateway answers the frames the test names and lets every other
// frame go to the real test gateway. It records what the daemon sent.
type fakeDeliveryGateway struct {
	mu      sync.Mutex
	sent    map[string][]json.RawMessage
	answers map[string]func(raw json.RawMessage) (any, error)
}

func (f *fakeDeliveryGateway) call(_ context.Context, typ string, params any) (json.RawMessage, bool, error) {
	f.mu.Lock()
	answer, ok := f.answers[typ]
	if !ok {
		f.mu.Unlock()
		return nil, false, nil
	}
	raw, err := json.Marshal(params)
	if err != nil {
		f.mu.Unlock()
		return nil, true, err
	}
	f.sent[typ] = append(f.sent[typ], raw)
	f.mu.Unlock()
	res, err := answer(raw)
	if err != nil {
		return nil, true, err
	}
	out, err := json.Marshal(res)
	return out, true, err
}

// newFakeDeliveryGateway answers change.submit with change ch_1 at the head
// the submit names.
func newFakeDeliveryGateway() *fakeDeliveryGateway {
	f := &fakeDeliveryGateway{sent: map[string][]json.RawMessage{}, answers: map[string]func(json.RawMessage) (any, error){}}
	f.answer(protocol.FrameChangeSubmit, func(raw json.RawMessage) (any, error) {
		var q protocol.ChangeSubmitRequest
		_ = json.Unmarshal(raw, &q)
		c := protocol.Change{ID: "ch_1", Project: q.Project, Branch: q.Branch, HeadCommit: q.HeadCommit, Uncommitted: q.Uncommitted,
			Revision: 1, Origin: q.Origin, Caller: q.SessionID, Title: q.Title, State: protocol.ChangeOpen, CreatedAt: 1}
		return protocol.ChangeSubmitResult{Change: deliveryTestView(c)}, nil
	})
	return f
}

func (f *fakeDeliveryGateway) answer(typ string, fn func(raw json.RawMessage) (any, error)) {
	f.mu.Lock()
	f.answers[typ] = fn
	f.mu.Unlock()
}

func (f *fakeDeliveryGateway) frames(typ string) []json.RawMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]json.RawMessage(nil), f.sent[typ]...)
}

func deliveryTestView(c protocol.Change) protocol.ChangeView {
	return protocol.ChangeView{Change: c, Steps: protocol.PipelineToday().Status(c, nil)}
}

func TestDeliveryDiffStatBoundedAndSafe(t *testing.T) {
	in := "good\x00name\n" + strings.Repeat("é", protocol.MaxDiffStatBytes)
	got := deliveryDiffStat(in)
	if len(got) > protocol.MaxDiffStatBytes || !utf8.ValidString(got) || strings.ContainsRune(got, '\x00') || !strings.Contains(got, "truncated") {
		t.Fatalf("unsafe diff stat: bytes=%d valid=%v", len(got), utf8.ValidString(got))
	}
}

func TestDeliverySubmitSummarizesTargetBranchDiff(t *testing.T) {
	n, f := startDeliveryNode(t)
	_, wt := deliveryWorktree(t)
	lc, _ := helloDelivery(t, n, "stat-submitter", wt, "claude-opus-5-5")
	lc.mustCall(protocol.OpChangeSubmit, protocol.ChangeSubmitArgs{Branch: "feat/x", TargetBranch: "main"})
	sent := f.frames(protocol.FrameChangeSubmit)
	if len(sent) != 1 {
		t.Fatalf("submit frames: %d", len(sent))
	}
	var q protocol.ChangeSubmitRequest
	if err := json.Unmarshal(sent[0], &q); err != nil {
		t.Fatal(err)
	}
	if !protocol.ValidCommit(q.BaseCommit) || !strings.Contains(q.DiffStat, "a.txt") {
		t.Fatalf("missing target diff: %+v", q)
	}
}

// A session that rebased onto a newer origin/main reports only its own files:
// the submit measures from the merge-base with the default branch, not from a
// local main that is behind.
func TestDeliverySubmitUsesTheNewerDefaultBranch(t *testing.T) {
	n, f := startDeliveryNode(t)
	repo, wt := deliveryWorktree(t)

	// Another person's work lands on origin/main; local main does not move.
	gitIn(t, repo, "checkout", "-q", "-b", "upstream")
	if err := os.WriteFile(filepath.Join(repo, "other.txt"), []byte("another change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "other_test.go"), []byte("package demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", "other.txt", "other_test.go")
	gitIn(t, repo, "commit", "-q", "-m", "other people's work")
	upstream := gitHead(t, repo, "upstream")
	gitIn(t, repo, "update-ref", "refs/remotes/origin/main", upstream)
	gitIn(t, repo, "checkout", "-q", "main")
	gitIn(t, repo, "branch", "-q", "-D", "upstream")
	gitIn(t, wt, "rebase", "-q", upstream)

	lc, _ := helloDelivery(t, n, "origin-submitter", wt, "claude-opus-5-5")
	lc.mustCall(protocol.OpChangeSubmit, protocol.ChangeSubmitArgs{Branch: "feat/x", TargetBranch: "main"})
	sent := f.frames(protocol.FrameChangeSubmit)
	var q protocol.ChangeSubmitRequest
	if len(sent) != 1 || json.Unmarshal(sent[0], &q) != nil {
		t.Fatalf("submit frames: %s", sent)
	}
	if q.BaseCommit != upstream {
		t.Errorf("the change base is %s, want the origin/main merge-base %s", q.BaseCommit, upstream)
	}
	if strings.Contains(q.DiffStat, "other.txt") || !strings.Contains(q.DiffStat, "a.txt") {
		t.Errorf("the diff stat counts the newer origin/main:\n%s", q.DiffStat)
	}
}

// A continuation whose change base is no longer an ancestor of its head
// still gets a diff stat. The previous change landed on main as a squash
// commit and the branch was rebased onto main, so the base is outside the
// branch's history. The stat is measured from the merge-base with main.
func TestDeliverySubmitRebasedContinuationDiffStat(t *testing.T) {
	t.Parallel()
	n, f := startDeliveryNode(t)
	repo := newRepo(t, "demo")
	wt := filepath.Join(filepath.Dir(repo), "demo-rebased")
	gitIn(t, repo, "worktree", "add", "-q", "-b", "feat/x", wt)
	if err := os.WriteFile(filepath.Join(wt, "prev.txt"), []byte("previous change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, wt, "add", "prev.txt")
	gitIn(t, wt, "commit", "-q", "-m", "previous change")
	prev := gitHead(t, wt, "HEAD")
	// main moves on before the previous change lands, so the landed commit
	// is new and prev stays outside main's history.
	if err := os.WriteFile(filepath.Join(repo, "main.txt"), []byte("main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", "main.txt")
	gitIn(t, repo, "commit", "-q", "-m", "main moves on")
	gitIn(t, repo, "cherry-pick", prev)
	if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, wt, "add", "a.txt")
	gitIn(t, wt, "commit", "-q", "-m", "next change")
	gitIn(t, wt, "rebase", "-q", "main")
	head := gitHead(t, wt, "HEAD")
	if exec.Command("git", "-C", wt, "merge-base", "--is-ancestor", prev, head).Run() == nil {
		t.Fatal("the scenario must leave the previous change outside the branch's history")
	}

	f.answer(protocol.FrameChangeGet, func(raw json.RawMessage) (any, error) {
		var q protocol.ChangeGetRequest
		_ = json.Unmarshal(raw, &q)
		return protocol.ChangeView{Change: protocol.Change{ID: q.ChangeID, Project: "demo", Branch: "feat/x",
			BaseCommit: prev, HeadCommit: prev, Revision: 1, State: protocol.ChangeOpen}}, nil
	})
	lc, _ := helloDelivery(t, n, "np-rebased", wt, "claude-opus-5-5")
	lc.mustCall(protocol.OpChangeSubmit, protocol.ChangeSubmitArgs{Branch: "feat/x", Change: "ch_prev"})
	frames := f.frames(protocol.FrameChangeSubmit)
	var q protocol.ChangeSubmitRequest
	if len(frames) == 0 || json.Unmarshal(frames[len(frames)-1], &q) != nil {
		t.Fatalf("no change.submit frame: %s", frames)
	}
	if q.ChangeID != "ch_prev" || q.HeadCommit != head {
		t.Fatalf("submit of the rebased continuation: %s", deliveryJSON(q))
	}
	if !strings.Contains(q.DiffStat, "a.txt") {
		t.Errorf("the rebased continuation sent no diff stat: %q", q.DiffStat)
	}
}

// A submit that names neither a change nor a target branch, or a target
// branch this folder does not hold, still gets a diff stat. It is measured
// from the merge-base with the default branch.
func TestDeliverySubmitWithoutABaseDiffStat(t *testing.T) {
	t.Parallel()
	for name, args := range map[string]protocol.ChangeSubmitArgs{
		"no target branch":          {Branch: "feat/x"},
		"target branch not in repo": {Branch: "feat/x", TargetBranch: "origin/main"},
	} {
		t.Run(name, func(t *testing.T) {
			n, f := startDeliveryNode(t)
			_, wt := deliveryWorktree(t)
			lc, _ := helloDelivery(t, n, "np-nobase", wt, "claude-opus-5-5")
			lc.mustCall(protocol.OpChangeSubmit, args)
			frames := f.frames(protocol.FrameChangeSubmit)
			var q protocol.ChangeSubmitRequest
			if len(frames) != 1 || json.Unmarshal(frames[0], &q) != nil {
				t.Fatalf("change.submit frames: %s", frames)
			}
			if !strings.Contains(q.DiffStat, "a.txt") {
				t.Errorf("the submit sent no diff stat: %q", q.DiffStat)
			}
		})
	}
}

// A continuation whose recorded base commit is not in this folder (it was
// made in another clone, or its objects are gone) still gets a diff stat from
// the merge-base with the default branch.
func TestDeliverySubmitContinueWithABaseUnknownToTheFolderDiffStat(t *testing.T) {
	t.Parallel()
	n, f := startDeliveryNode(t)
	_, wt := deliveryWorktree(t)
	unknown := "0123456789abcdef0123456789abcdef01234567"
	f.answer(protocol.FrameChangeGet, func(raw json.RawMessage) (any, error) {
		var q protocol.ChangeGetRequest
		_ = json.Unmarshal(raw, &q)
		return protocol.ChangeView{Change: protocol.Change{ID: q.ChangeID, Project: "demo", Branch: "feat/x",
			BaseCommit: unknown, HeadCommit: unknown, Revision: 1, State: protocol.ChangeOpen}}, nil
	})
	lc, _ := helloDelivery(t, n, "np-unknown-base", wt, "claude-opus-5-5")
	lc.mustCall(protocol.OpChangeSubmit, protocol.ChangeSubmitArgs{Branch: "feat/x", Change: "ch_prev"})
	frames := f.frames(protocol.FrameChangeSubmit)
	var q protocol.ChangeSubmitRequest
	if len(frames) == 0 || json.Unmarshal(frames[len(frames)-1], &q) != nil {
		t.Fatalf("no change.submit frame: %s", frames)
	}
	if !strings.Contains(q.DiffStat, "a.txt") {
		t.Errorf("the submit sent no diff stat: %q", q.DiffStat)
	}
}

func TestDeliveryDirectOwnerReportRoutes(t *testing.T) {
	n, f := startDeliveryNode(t)
	_, wt := deliveryWorktree(t)
	lc, _ := helloDelivery(t, n, "owner-reporter", wt, "claude-opus-5-5")
	f.answer(protocol.FrameStepReport, func(raw json.RawMessage) (any, error) {
		return protocol.StepReportResult{Change: deliveryTestView(protocol.Change{ID: "ch_1"})}, nil
	})
	_, err := lc.call(protocol.OpStepReport, protocol.StepReportArgs{Change: "ch_1", StepRef: protocol.StepRef{Step: protocol.StepTest}, Result: protocol.StepResultPass, Commit: strings.Repeat("a", 40), DoneBy: protocol.EvidenceByOwner})
	if err == nil {
		t.Fatal("owner attribution accepted from a session")
	}
	if len(f.frames(protocol.FrameStepReport)) != 0 {
		t.Fatal("refused owner report reached the gateway")
	}
}

// startDeliveryNode starts a daemon whose delivery frames go to a fake
// gateway. The fake answers the delivery frames with a stored change built
// from the request.
func startDeliveryNode(t *testing.T) (*node, *fakeDeliveryGateway) {
	return startDeliveryNodeWithConfig(t, nil)
}

func startDeliveryNodeWithConfig(t *testing.T, configure func(*Config)) (*node, *fakeDeliveryGateway) {
	t.Helper()
	f := newFakeDeliveryGateway()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi", cfg: func(c *Config) {
		c.testGatewayCall = f.call
		if configure != nil {
			configure(c)
		}
	}})
	return n, f
}

func deliveryTestRepoResolver() *repoinfo.Resolver {
	resolver := repoinfo.New()
	resolver.Timeout = 30 * time.Second
	return resolver
}

// helloDelivery connects a Pi session in cwd that runs model, and returns the
// client and its session ID.
func helloDelivery(t *testing.T, n *node, nativeID, cwd, model string) (*localClient, string) {
	t.Helper()
	lc := dialLocal(t, n.sock)
	lc.AutoAck = true
	res := lc.mustCall("hello", map[string]any{"client": "pi", "harness": "pi", "native_id": nativeID, "cwd": cwd, "status": "idle", "model": model})
	var r struct {
		SessionID string `json:"session_id"`
	}
	_ = json.Unmarshal(res, &r)
	if r.SessionID == "" {
		t.Fatal("hello returned no session_id")
	}
	return lc, r.SessionID
}

func gitHead(t *testing.T, dir, rev string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", dir, "rev-parse", rev).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// deliveryWorktree makes a repository demo with a linked worktree on branch
// feat/x that has one commit more than main.
func deliveryWorktree(t *testing.T) (repo, wt string) {
	t.Helper()
	repo = newRepo(t, "demo")
	wt = filepath.Join(filepath.Dir(repo), "demo-feat")
	gitIn(t, repo, "worktree", "add", "-q", "-b", "feat/x", wt)
	if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, wt, "add", "a.txt")
	gitIn(t, wt, "commit", "-q", "-m", "feat")
	return repo, wt
}

// A submit from a session in a linked worktree sends the session's project,
// the branch, the branch head as a full hash, and whether the worktree has
// changes that are not committed. The session and its model come from the
// daemon, never from the arguments.
func TestChangeSubmitFromWorktreeSession(t *testing.T) {
	t.Parallel()
	n, f := startDeliveryNode(t)
	_, wt := deliveryWorktree(t)
	lc, sid := helloDelivery(t, n, "np-submit", wt, "claude-opus-5-5")
	head := gitHead(t, wt, "HEAD")

	res := lc.mustCall(protocol.OpChangeSubmit, protocol.ChangeSubmitArgs{Branch: "feat/x", Title: "Add a"})
	var out protocol.ChangeSubmitResult
	if err := json.Unmarshal(res, &out); err != nil || out.Change.Change.ID != "ch_1" {
		t.Fatalf("submit result %s: %v", res, err)
	}
	sent := f.frames(protocol.FrameChangeSubmit)
	if len(sent) != 1 {
		t.Fatalf("change.submit sent %d times", len(sent))
	}
	var q protocol.ChangeSubmitRequest
	_ = json.Unmarshal(sent[0], &q)
	// A new change with no target branch is measured from the default
	// branch, so it carries a stat of its own file.
	if !strings.Contains(q.DiffStat, "a.txt") {
		t.Fatalf("the new change sent no diff stat: %s", deliveryJSON(q))
	}
	q.DiffStat = ""
	want := protocol.ChangeSubmitRequest{SessionID: sid, Project: "demo", Branch: "feat/x", HeadCommit: head, Title: "Add a",
		Origin: protocol.ChangeOrigin{Kind: protocol.OriginSession, SessionID: sid, Model: "claude-opus-5-5", ModelFamily: "anthropic"}}
	if deliveryJSON(q) != deliveryJSON(want) {
		t.Fatalf("change.submit\n got %s\nwant %s", deliveryJSON(q), deliveryJSON(want))
	}
	if len(q.HeadCommit) != 40 {
		t.Fatalf("head commit %q is not a full hash", q.HeadCommit)
	}

	// A changed file in the worktree makes the submit uncommitted.
	if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	lc.mustCall(protocol.OpChangeSubmit, protocol.ChangeSubmitArgs{Branch: "feat/x", Change: "ch_1"})
	sent = f.frames(protocol.FrameChangeSubmit)
	q = protocol.ChangeSubmitRequest{}
	_ = json.Unmarshal(sent[len(sent)-1], &q)
	if !q.Uncommitted || q.HeadCommit != head || q.ChangeID != "ch_1" {
		t.Fatalf("submit with a changed file: %s", sent[len(sent)-1])
	}

	// Without a branch, the session's own branch is the change's branch.
	lc.mustCall(protocol.OpChangeSubmit, protocol.ChangeSubmitArgs{})
	sent = f.frames(protocol.FrameChangeSubmit)
	q = protocol.ChangeSubmitRequest{}
	_ = json.Unmarshal(sent[len(sent)-1], &q)
	if q.Branch != "feat/x" || q.HeadCommit != head {
		t.Fatalf("submit without a branch: %s", sent[len(sent)-1])
	}
}

// fixes and fixes_severity reach the gateway's change.submit frame, which
// records the defect on the worker that made the fixed change.
func TestChangeSubmitCarriesFixes(t *testing.T) {
	t.Parallel()
	n, f := startDeliveryNode(t)
	_, wt := deliveryWorktree(t)
	lc, _ := helloDelivery(t, n, "np-fixes", wt, "claude-opus-5-5")
	lc.mustCall(protocol.OpChangeSubmit, protocol.ChangeSubmitArgs{Branch: "feat/x", Fixes: "ch_shipped", FixesSeverity: 3})
	sent := f.frames(protocol.FrameChangeSubmit)
	var q protocol.ChangeSubmitRequest
	if len(sent) != 1 || json.Unmarshal(sent[0], &q) != nil || q.Fixes != "ch_shipped" || q.FixesSeverity != 3 {
		t.Fatalf("change.submit frames: %s", sent)
	}
	if _, err := lc.call(protocol.OpChangeSubmit, protocol.ChangeSubmitArgs{Branch: "feat/x", Fixes: "bad"}); err == nil {
		t.Fatal("a fixes that is not a change ID was sent")
	}
}

// A submit for a branch checked out in another worktree takes that branch's
// head, and the changes of that worktree, not of the session's folder.
func TestChangeSubmitOtherBranchOfTheRepository(t *testing.T) {
	t.Parallel()
	n, f := startDeliveryNode(t)
	repo, wt := deliveryWorktree(t)
	if err := os.WriteFile(filepath.Join(wt, "b.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	lc, _ := helloDelivery(t, n, "np-other", repo, "deepseek/deepseek-v4-pro")
	lc.mustCall(protocol.OpChangeSubmit, protocol.ChangeSubmitArgs{Branch: "feat/x"})
	var q protocol.ChangeSubmitRequest
	_ = json.Unmarshal(f.frames(protocol.FrameChangeSubmit)[0], &q)
	if q.HeadCommit != gitHead(t, repo, "feat/x") || !q.Uncommitted || q.Origin.ModelFamily != "deepseek" {
		t.Fatalf("submit of feat/x from the main checkout: %s", deliveryJSON(q))
	}
}

// A caller that submits a new revision with change=... and no target branch
// takes the base commit from the change, so the diff stat and sensitive path
// are computed instead of "diff unavailable".
func TestChangeSubmitContinueComputesDiffFromChangeBase(t *testing.T) {
	t.Parallel()
	n, f := startDeliveryNode(t)
	repo := newRepo(t, "demo")
	wt := filepath.Join(filepath.Dir(repo), "demo-sensitive")
	gitIn(t, repo, "worktree", "add", "-q", "-b", "feat/x", wt)
	if err := os.MkdirAll(filepath.Join(wt, "internal/gateway"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "internal/gateway/store.go"), []byte("package gateway\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, wt, "add", ".")
	gitIn(t, wt, "commit", "-q", "-m", "sensitive change")
	base, head := gitHead(t, repo, "main"), gitHead(t, wt, "HEAD")
	f.answer(protocol.FrameChangeGet, func(raw json.RawMessage) (any, error) {
		var q protocol.ChangeGetRequest
		_ = json.Unmarshal(raw, &q)
		return protocol.ChangeView{Change: protocol.Change{ID: q.ChangeID, Project: "demo", Branch: "feat/x",
			BaseCommit: base, HeadCommit: head, Revision: 1, State: protocol.ChangeOpen}}, nil
	})
	lc, _ := helloDelivery(t, n, "np-continue", wt, "claude-opus-5-5")
	lc.mustCall(protocol.OpChangeSubmit, protocol.ChangeSubmitArgs{Branch: "feat/x", Change: "ch_prev"})
	frames := f.frames(protocol.FrameChangeSubmit)
	if len(frames) == 0 {
		t.Fatal("no change.submit frame")
	}
	var q protocol.ChangeSubmitRequest
	_ = json.Unmarshal(frames[len(frames)-1], &q)
	if q.ChangeID != "ch_prev" || q.BaseCommit != base {
		t.Fatalf("continue submit base %q, want %q: %s", q.BaseCommit, base, deliveryJSON(q))
	}
	if !strings.Contains(q.DiffStat, "internal/gateway/store.go") {
		t.Fatalf("diff stat %q", q.DiffStat)
	}
}

// A submit that git cannot back is refused before the gateway sees it, with a
// reason the agent can act on.
func TestChangeSubmitRefusals(t *testing.T) {
	t.Parallel()
	n, f := startDeliveryNode(t)
	repo, wt := deliveryWorktree(t)
	lc, _ := helloDelivery(t, n, "np-refuse", wt, "claude-opus-5-5")
	plain := t.TempDir()
	lcPlain, _ := helloDelivery(t, n, "np-plain", plain, "claude-opus-5-5")
	unknown := strings.Repeat("b", 40)
	for _, tc := range []struct {
		lc   *localClient
		args protocol.ChangeSubmitArgs
		want string
	}{
		{lc, protocol.ChangeSubmitArgs{Branch: "no/such"}, `branch "no/such"`},
		{lc, protocol.ChangeSubmitArgs{Branch: "feat/x", Commit: unknown}, unknown},
		{lc, protocol.ChangeSubmitArgs{Branch: "feat/x", Commit: gitHead(t, repo, "main~0") + "x"}, "full hash"},
		{lc, protocol.ChangeSubmitArgs{Branch: "feat/x", Project: "other"}, `project "other"`},
		{lcPlain, protocol.ChangeSubmitArgs{Branch: "main"}, "not in a git repository"},
	} {
		_, err := tc.lc.call(protocol.OpChangeSubmit, tc.args)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("submit %+v: %v, want an error with %q", tc.args, err, tc.want)
		}
	}
	// A commit on the branch that is not its head is not the head either.
	_, err := lc.call(protocol.OpChangeSubmit, protocol.ChangeSubmitArgs{Branch: "main", Commit: gitHead(t, repo, "feat/x")})
	if err == nil || !strings.Contains(err.Error(), "is not on branch") {
		t.Errorf("commit of feat/x submitted as main: %v", err)
	}
	if got := f.frames(protocol.FrameChangeSubmit); len(got) != 0 {
		t.Fatalf("refused submits reached the gateway: %s", got)
	}
}

// A worker does not submit changes itself: its hand-back does.
func TestChangeSubmitRefusedForWorkers(t *testing.T) {
	t.Parallel()
	n, f := startDeliveryNode(t)
	_, wt := deliveryWorktree(t)
	lc, _ := helloDelivery(t, n, "np-worker", wt, "claude-opus-5-5")
	n.d.mu.Lock()
	for _, ls := range n.d.sessions {
		if ls.info.NativeID == "np-worker" {
			ls.info.Worker = &protocol.WorkerInfo{ID: "w_1", Owner: "s_caller"}
		}
	}
	n.d.mu.Unlock()
	for _, op := range []string{protocol.OpChangeSubmit, protocol.OpStepClaim, protocol.OpStepReport} {
		_, err := lc.call(op, map[string]any{"branch": "feat/x", "ask": "i_1", "result": "close", "reason": "x"})
		if err == nil || !strings.Contains(err.Error(), "worker") {
			t.Errorf("%s from a worker: %v", op, err)
		}
	}
	if got := f.frames(protocol.FrameChangeSubmit); len(got) != 0 {
		t.Fatalf("a worker's submit reached the gateway: %s", got)
	}
}

// A report names the reporting session; done_by is accepted only for a worker
// that session started, as the gateway's session record says.
func TestStepReportDoneBy(t *testing.T) {
	t.Parallel()
	n, f := startDeliveryNode(t)
	_, wt := deliveryWorktree(t)
	lc, sid := helloDelivery(t, n, "np-report", wt, "claude-opus-5-5")
	commit := gitHead(t, wt, "HEAD")
	agents := map[string]protocol.AgentView{
		"s_mine":    {SessionID: "s_mine", Worker: &protocol.WorkerInfo{ID: "w_1", Owner: sid}},
		"s_foreign": {SessionID: "s_foreign", Worker: &protocol.WorkerInfo{ID: "w_2", Owner: "s_someone_else"}},
		"s_plain":   {SessionID: "s_plain"},
	}
	f.answer("query.agent", func(raw json.RawMessage) (any, error) {
		var q protocol.QueryAgent
		_ = json.Unmarshal(raw, &q)
		a, ok := agents[q.SessionID]
		if !ok {
			return nil, errors.New("unknown session " + q.SessionID)
		}
		return map[string]any{"agent": a}, nil
	})
	f.answer(protocol.FrameStepReport, func(raw json.RawMessage) (any, error) {
		var q protocol.StepReportRequest
		_ = json.Unmarshal(raw, &q)
		c := protocol.Change{ID: q.ChangeID, Project: "demo", Branch: "feat/x", HeadCommit: q.Commit, Revision: 1,
			Origin: protocol.ChangeOrigin{Kind: protocol.OriginSession, SessionID: sid}, State: protocol.ChangeOpen, CreatedAt: 1}
		by := q.SessionID
		if q.DoneBy != "" {
			by = q.DoneBy
		}
		ev := protocol.Evidence{ChangeID: q.ChangeID, Revision: 1, StepRef: q.StepRef, Result: q.Result, Commit: q.Commit, Fields: q.Fields, By: by, ReportedBy: q.SessionID, At: 2}
		return protocol.StepReportResult{Evidence: ev, Change: deliveryTestView(c)}, nil
	})
	report := func(doneBy string) (json.RawMessage, error) {
		return lc.call(protocol.OpStepReport, protocol.StepReportArgs{Change: "ch_1", StepRef: protocol.StepRef{Step: protocol.StepReview},
			Result: protocol.StepResultPass, Commit: commit, Fields: map[string]string{protocol.FieldFindingsOpen: "0"}, DoneBy: doneBy, Note: "ok"})
	}

	for doneBy, want := range map[string]string{
		"s_foreign": "s_foreign is not a worker you started",
		"s_plain":   "s_plain is not a worker you started",
		"s_gone":    "unknown session s_gone",
	} {
		if _, err := report(doneBy); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("done_by %s: %v, want %q", doneBy, err, want)
		}
	}
	if got := f.frames(protocol.FrameStepReport); len(got) != 0 {
		t.Fatalf("refused reports reached the gateway: %s", got)
	}

	res, err := report("s_mine")
	if err != nil {
		t.Fatalf("done_by of my worker: %v", err)
	}
	var out protocol.StepReportReply
	if err := json.Unmarshal(res, &out); err != nil || out.Step != "review" || out.Result != protocol.StepResultPass {
		t.Fatalf("report result %s: %v", res, err)
	}
	var q protocol.StepReportRequest
	_ = json.Unmarshal(f.frames(protocol.FrameStepReport)[0], &q)
	want := protocol.StepReportRequest{SessionID: sid, ChangeID: "ch_1", StepRef: protocol.StepRef{Step: protocol.StepReview}, Result: protocol.StepResultPass,
		Commit: commit, Fields: map[string]string{protocol.FieldFindingsOpen: "0"}, DoneBy: "s_mine", Note: "ok"}
	if deliveryJSON(q) != deliveryJSON(want) {
		t.Fatalf("step.report\n got %s\nwant %s", deliveryJSON(q), deliveryJSON(want))
	}

	// Without done_by, or with the reporter itself, the reporter did the work.
	for _, doneBy := range []string{"", sid} {
		if _, err := report(doneBy); err != nil {
			t.Fatalf("done_by %q: %v", doneBy, err)
		}
		sent := f.frames(protocol.FrameStepReport)
		q = protocol.StepReportRequest{}
		_ = json.Unmarshal(sent[len(sent)-1], &q)
		if q.DoneBy != "" || q.SessionID != sid {
			t.Fatalf("done_by %q sent %s", doneBy, sent[len(sent)-1])
		}
	}
}

// changes_find passes its filters to change.list, with caller "me" as the
// caller's own session, and reads one change with change.get.
func TestChangesFindPassesFilters(t *testing.T) {
	t.Parallel()
	n, f := startDeliveryNode(t)
	_, wt := deliveryWorktree(t)
	lc, sid := helloDelivery(t, n, "np-find", wt, "claude-opus-5-5")
	c := protocol.Change{ID: "ch_2", Project: "demo", Branch: "feat/x", HeadCommit: strings.Repeat("a", 40), Revision: 1,
		Origin: protocol.ChangeOrigin{Kind: protocol.OriginSession, SessionID: sid}, State: protocol.ChangeMerged, CreatedAt: 1}
	f.answer(protocol.FrameChangeList, func(json.RawMessage) (any, error) {
		return protocol.ChangeListResult{Changes: []protocol.ChangeView{{Change: c}}, Next: "ch_2"}, nil
	})
	f.answer(protocol.FrameChangeGet, func(json.RawMessage) (any, error) {
		return deliveryTestView(c), nil
	})

	res := lc.mustCall(protocol.OpChangesFind, protocol.ChangesFindArgs{Project: "demo", State: protocol.ChangeMerged, Caller: protocol.ChangesCallerMe, Limit: 5, Cursor: "ch_9"})
	var q protocol.ChangeListRequest
	_ = json.Unmarshal(f.frames(protocol.FrameChangeList)[0], &q)
	if want := (protocol.ChangeListRequest{Project: "demo", State: protocol.ChangeMerged, Caller: sid, Limit: 5, After: "ch_9"}); q != want {
		t.Fatalf("change.list %+v, want %+v", q, want)
	}
	var out protocol.ChangesFindResult
	if err := json.Unmarshal(res, &out); err != nil || len(out.Items) != 1 || out.Items[0].Change.ID != "ch_2" || out.NextCursor != "ch_2" || out.Total != 1 {
		t.Fatalf("changes_find result %s: %v", res, err)
	}
	if out.Items[0].Steps == nil {
		t.Fatalf("steps must be a list, even an empty one: %s", res)
	}

	// caller anyone sends no caller; the default state is the gateway's.
	lc.mustCall(protocol.OpChangesFind, protocol.ChangesFindArgs{Caller: protocol.ChangesCallerAnyone})
	sent := f.frames(protocol.FrameChangeList)
	q = protocol.ChangeListRequest{}
	_ = json.Unmarshal(sent[len(sent)-1], &q)
	if q != (protocol.ChangeListRequest{}) {
		t.Fatalf("change.list for anyone: %+v", q)
	}

	res = lc.mustCall(protocol.OpChangesFind, protocol.ChangesFindArgs{Change: "ch_2"})
	var g protocol.ChangeGetRequest
	_ = json.Unmarshal(f.frames(protocol.FrameChangeGet)[0], &g)
	out = protocol.ChangesFindResult{}
	if err := json.Unmarshal(res, &out); err != nil || g.ChangeID != "ch_2" || len(out.Items) != 1 || out.Total != 1 || out.NextCursor != "" {
		t.Fatalf("changes_find of one change: sent %+v, got %s: %v", g, res, err)
	}

	if _, err := lc.call(protocol.OpChangesFind, protocol.ChangesFindArgs{Caller: "you"}); err == nil || !strings.Contains(err.Error(), "caller") {
		t.Fatalf("bad caller: %v", err)
	}
}

// A list of changes is concise by default: a row keeps what picks the next
// step and drops the done checklist, the evidence notes and the steps that are
// not next, so a poll stays small. detail full returns today's rows, and a
// read of one change is always full.
func TestChangesFindListIsConciseByDefault(t *testing.T) {
	t.Parallel()
	n, f := startDeliveryNode(t)
	_, wt := deliveryWorktree(t)
	lc, sid := helloDelivery(t, n, "np-concise", wt, "claude-opus-5-5")
	note := strings.Repeat("the review read every file it was given and found nothing to change. ", 60)
	var done []string
	for i := 0; i < 12; i++ {
		done = append(done, fmt.Sprintf("outcome %02d: %s", i, strings.Repeat("x", 80)))
	}
	var rows []protocol.ChangeView
	for _, id := range []string{"ch_1", "ch_2"} {
		c := protocol.Change{ID: id, Project: "demo", Branch: "feat/" + id, HeadCommit: strings.Repeat("a", 40), Revision: 1,
			Origin: protocol.ChangeOrigin{Kind: protocol.OriginSession, SessionID: sid, Model: "claude-opus-5-5"},
			Done:   done, State: protocol.ChangeOpen, CreatedAt: 1}
		ev := []protocol.Evidence{{ChangeID: id, Revision: 1, Step: protocol.StepAccept, Result: protocol.StepResultPass,
			Commit: c.HeadCommit, By: sid, At: 2, Note: note}}
		rows = append(rows, protocol.ChangeView{Change: c, Steps: protocol.PipelineToday().Status(c, ev)})
	}
	f.answer(protocol.FrameChangeList, func(json.RawMessage) (any, error) {
		return protocol.ChangeListResult{Changes: rows}, nil
	})
	f.answer(protocol.FrameChangeGet, func(json.RawMessage) (any, error) {
		return rows[0], nil
	})

	list := lc.mustCall(protocol.OpChangesFind, protocol.ChangesFindArgs{Project: "demo"})
	var concise protocol.ChangesFindResult
	if err := json.Unmarshal(list, &concise); err != nil || len(concise.Items) != 2 {
		t.Fatalf("concise list %s: %v", list, err)
	}
	for _, item := range concise.Items {
		raw := deliveryJSON(item)
		if len(raw) >= 1024 {
			t.Errorf("concise row %s is %d bytes, want under 1 KB", item.Change.ID, len(raw))
		}
		if strings.Contains(raw, "outcome") || strings.Contains(raw, "review read every file") {
			t.Errorf("concise row %s keeps the done list or an evidence note: %s", item.Change.ID, raw)
		}
		if len(item.Steps) == 0 {
			t.Errorf("concise row %s has no ready or running step", item.Change.ID)
		}
		for _, st := range item.Steps {
			switch st.State {
			case protocol.StepStateReady, protocol.StepStateRunning, protocol.StepStateFailed:
			default:
				t.Errorf("concise row %s keeps a %s step %s", item.Change.ID, st.State, st.Step)
			}
		}
	}

	full := lc.mustCall(protocol.OpChangesFind, protocol.ChangesFindArgs{Project: "demo", Detail: protocol.ChangesDetailFull})
	var fullList protocol.ChangesFindResult
	if err := json.Unmarshal(full, &fullList); err != nil || len(fullList.Items) != 2 {
		t.Fatalf("full list %s: %v", full, err)
	}
	for i, item := range fullList.Items {
		if got, want := deliveryJSON(item), deliveryJSON(rows[i]); got != want {
			t.Errorf("detail full row %d\n got %s\nwant %s", i, got, want)
		}
	}

	one := lc.mustCall(protocol.OpChangesFind, protocol.ChangesFindArgs{Change: "ch_1"})
	if raw := string(one); !strings.Contains(raw, "outcome 11") || !strings.Contains(raw, "review read every file") {
		t.Errorf("reading one change drops its done list or evidence: %s", raw)
	}

	if _, err := lc.call(protocol.OpChangesFind, protocol.ChangesFindArgs{Detail: "some"}); err == nil || !strings.Contains(err.Error(), "detail") {
		t.Errorf("bad detail: %v", err)
	}
}

// A concise row keeps a failed step with its owner, so the poll shows what
// failed and who has to act. The failed evidence and its note stay with the
// full read of the change.
func TestChangesFindConciseKeepsAFailedStep(t *testing.T) {
	t.Parallel()
	n, f := startDeliveryNode(t)
	_, wt := deliveryWorktree(t)
	lc, sid := helloDelivery(t, n, "np-failed", wt, "claude-opus-5-5")
	note := strings.Repeat("the accept check read the diff and found a missing test for the new branch. ", 30)
	c := protocol.Change{ID: "ch_1", Project: "demo", Branch: "feat/ch_1", HeadCommit: strings.Repeat("a", 40), Revision: 1,
		Origin: protocol.ChangeOrigin{Kind: protocol.OriginSession, SessionID: sid, Model: "claude-opus-5-5"},
		State:  protocol.ChangeOpen, CreatedAt: 1}
	ev := []protocol.Evidence{{ChangeID: "ch_1", Revision: 1, Step: protocol.StepAccept, Result: protocol.StepResultFail,
		Commit: c.HeadCommit, By: sid, At: 2, Note: note}}
	row := protocol.ChangeView{Change: c, Steps: protocol.PipelineToday().Status(c, ev)}
	f.answer(protocol.FrameChangeList, func(json.RawMessage) (any, error) {
		return protocol.ChangeListResult{Changes: []protocol.ChangeView{row}}, nil
	})

	list := lc.mustCall(protocol.OpChangesFind, protocol.ChangesFindArgs{Project: "demo"})
	var concise protocol.ChangesFindResult
	if err := json.Unmarshal(list, &concise); err != nil || len(concise.Items) != 1 {
		t.Fatalf("concise list %s: %v", list, err)
	}
	item := concise.Items[0]
	raw := deliveryJSON(item)
	if len(raw) >= 1024 {
		t.Errorf("concise row is %d bytes, want under 1 KB: %s", len(raw), raw)
	}
	if strings.Contains(raw, "missing test for the new branch") {
		t.Errorf("concise row keeps the failed evidence note: %s", raw)
	}

	accept, ok := protocol.PipelineToday().Find(protocol.StepRef{Step: protocol.StepAccept})
	if !ok {
		t.Fatal("the pipeline has no accept step")
	}
	var failed []protocol.StepStatus
	for _, st := range item.Steps {
		if st.State == protocol.StepStateFailed {
			failed = append(failed, st)
		}
	}
	if len(failed) != 1 {
		t.Fatalf("concise row has %d failed steps, want the accept step: %s", len(failed), raw)
	}
	if got := failed[0]; got.Step != protocol.StepAccept || got.Owner != accept.Owner {
		t.Errorf("failed step is %s owned by %+v, want accept owned by %+v", got.Step, got.Owner, accept.Owner)
	}
	if failed[0].Evidence != nil || failed[0].Note != "" || len(failed[0].Missing) != 0 {
		t.Errorf("failed step keeps evidence, a note or missing items: %+v", failed[0])
	}
}

// An error of the gateway reaches the agent as it is.
func TestDeliveryGatewayErrorsReachTheAgent(t *testing.T) {
	t.Parallel()
	n, f := startDeliveryNode(t)
	_, wt := deliveryWorktree(t)
	lc, _ := helloDelivery(t, n, "np-errors", wt, "claude-opus-5-5")
	commit := gitHead(t, wt, "HEAD")
	f.answer(protocol.FrameStepReport, func(json.RawMessage) (any, error) {
		return nil, errors.New("commit " + commit[:8] + " is not the head of change ch_1 (revision 2 is at bbbbbbbb)")
	})
	_, err := lc.call(protocol.OpStepReport, protocol.StepReportArgs{Change: "ch_1", StepRef: protocol.StepRef{Step: protocol.StepTest}, Result: protocol.StepResultPass, Commit: commit})
	if err == nil || !strings.Contains(err.Error(), "is not the head of change ch_1 (revision 2 is at bbbbbbbb)") {
		t.Fatalf("gateway refusal: %v", err)
	}
	// A report the contract refuses never reaches the gateway.
	_, err = lc.call(protocol.OpStepReport, protocol.StepReportArgs{Change: "ch_1", StepRef: protocol.StepRef{Step: protocol.StepTest}, Result: protocol.StepResultPass, Commit: "short"})
	if err == nil || !strings.Contains(err.Error(), "full hash") {
		t.Fatalf("report with short commit: %v", err)
	}
	if got := f.frames(protocol.FrameStepReport); len(got) != 1 {
		t.Fatalf("step.report sent %d times, want 1", len(got))
	}
}

func deliveryJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// The owner's TUI reads changes through changes_owner_find as the "cli"
// client, without a session. It sees every change (caller anyone), reads one change,
// and may not ask for "me" (the owner has no session whose changes those are).
// The write methods stay closed to it.
func TestChangesFindForTheOwnersTUI(t *testing.T) {
	t.Parallel()
	n, f := startDeliveryNode(t)
	c := protocol.Change{ID: "ch_7", Project: "demo", Branch: "feat/x", HeadCommit: strings.Repeat("a", 40), Revision: 1,
		Origin: protocol.ChangeOrigin{Kind: protocol.OriginSession, SessionID: "s_other"}, State: protocol.ChangeOpen, CreatedAt: 1}
	f.answer(protocol.FrameChangeList, func(json.RawMessage) (any, error) {
		return protocol.ChangeListResult{Changes: []protocol.ChangeView{{Change: c}}, Next: "ch_7"}, nil
	})
	f.answer(protocol.FrameChangeGet, func(json.RawMessage) (any, error) { return deliveryTestView(c), nil })

	cli := dialLocal(t, n.sock)
	cli.mustCall("hello", map[string]any{"client": "cli"})
	res := cli.mustCall(protocol.OpChangesOwnerFind, protocol.ChangesFindArgs{State: protocol.ChangeListActive, Limit: 50, Cursor: "ch_9"})
	var out protocol.ChangesFindResult
	if err := json.Unmarshal(res, &out); err != nil || len(out.Items) != 1 || out.Items[0].Change.ID != "ch_7" || out.NextCursor != "ch_7" {
		t.Fatalf("owner list %s: %v", res, err)
	}
	var q protocol.ChangeListRequest
	_ = json.Unmarshal(f.frames(protocol.FrameChangeList)[0], &q)
	if want := (protocol.ChangeListRequest{State: protocol.ChangeListActive, Limit: 50, After: "ch_9"}); q != want {
		t.Fatalf("change.list %+v, want %+v", q, want)
	}
	res = cli.mustCall(protocol.OpChangesOwnerFind, protocol.ChangesFindArgs{Change: "ch_7"})
	out = protocol.ChangesFindResult{}
	if err := json.Unmarshal(res, &out); err != nil || len(out.Items) != 1 || out.Items[0].Change.ID != "ch_7" {
		t.Fatalf("owner get %s: %v", res, err)
	}
	if _, err := cli.call(protocol.OpChangesOwnerFind, protocol.ChangesFindArgs{Caller: protocol.ChangesCallerMe}); err == nil || !strings.Contains(err.Error(), "caller") {
		t.Fatalf("owner asked for me: %v", err)
	}
	// The owner method is not for agents, and the agent method stays closed
	// to the TUI's client.
	lc, _ := helloDelivery(t, n, "np-owner-find", t.TempDir(), "claude-opus-5-5")
	if _, err := lc.call(protocol.OpChangesOwnerFind, protocol.ChangesFindArgs{}); err == nil || !strings.Contains(err.Error(), "only available to the owner") {
		t.Fatalf("an agent session called the owner read: %v", err)
	}
	for _, method := range []string{protocol.OpChangeSubmit, protocol.OpStepClaim, protocol.OpStepReport, protocol.OpChangesFind} {
		if _, err := cli.call(method, map[string]any{}); err == nil || !strings.Contains(err.Error(), "not available to cli clients") {
			t.Fatalf("%s from the owner's TUI: %v", method, err)
		}
	}
}

// The owner's TUI records a To try check through changes_owner_report. The
// daemon reports it as the owner's own pass or fail on the merged commit, in
// the after-merge verify step.
func TestChangesOwnerReportTriesAReleasedChange(t *testing.T) {
	t.Parallel()
	n, f := startDeliveryNode(t)
	merged := strings.Repeat("b", 40)
	c := protocol.Change{ID: "ch_9", Project: "demo", Branch: "feat/x", HeadCommit: strings.Repeat("a", 40),
		MergedCommit: merged, Revision: 1, Origin: protocol.ChangeOrigin{Kind: protocol.OriginSession, SessionID: "s_other"},
		State: protocol.ChangeMerged, CreatedAt: 1}
	f.answer(protocol.FrameChangeGet, func(json.RawMessage) (any, error) { return deliveryTestView(c), nil })
	f.answer(protocol.FrameStepReport, func(raw json.RawMessage) (any, error) {
		var q protocol.StepReportRequest
		if err := json.Unmarshal(raw, &q); err != nil {
			return nil, err
		}
		return protocol.StepReportResult{Evidence: protocol.Evidence{ChangeID: c.ID, StepRef: q.StepRef, Result: q.Result, Commit: q.Commit, By: q.DoneBy, Note: q.Note},
			Change: deliveryTestView(c)}, nil
	})
	cli := dialLocal(t, n.sock)
	cli.mustCall("hello", map[string]any{"client": "cli"})
	cli.mustCall(protocol.OpChangesOwnerReport, protocol.ChangesOwnerReportArgs{Change: c.ID, Result: protocol.StepResultPass, Note: "checked by the owner in the TUI"})
	sent := f.frames(protocol.FrameStepReport)
	if len(sent) != 1 {
		t.Fatalf("step.report sent %d times", len(sent))
	}
	var q protocol.StepReportRequest
	if err := json.Unmarshal(sent[0], &q); err != nil {
		t.Fatal(err)
	}
	want := protocol.StepReportRequest{SessionID: n.d.ownerSessionID(), ChangeID: c.ID,
		StepRef: protocol.StepRef{Step: protocol.StepVerify, AfterMerge: true},
		Result:  protocol.StepResultPass, Commit: merged, DoneBy: protocol.EvidenceByOwner, Note: "checked by the owner in the TUI"}
	if q.SessionID != want.SessionID || q.ChangeID != want.ChangeID || q.StepRef != want.StepRef ||
		q.Result != want.Result || q.Commit != want.Commit || q.DoneBy != want.DoneBy || q.Note != want.Note {
		t.Fatalf("step.report %+v, want %+v", q, want)
	}
	// A fail needs the owner's line, and an agent session cannot report it.
	if _, err := cli.call(protocol.OpChangesOwnerReport, protocol.ChangesOwnerReportArgs{Change: c.ID, Result: protocol.StepResultFail}); err == nil || !strings.Contains(err.Error(), "note") {
		t.Fatalf("a fail with no line: %v", err)
	}
	lc, _ := helloDelivery(t, n, "np-owner-report", t.TempDir(), "claude-opus-5-5")
	if _, err := lc.call(protocol.OpChangesOwnerReport, protocol.ChangesOwnerReportArgs{Change: c.ID, Result: protocol.StepResultPass}); err == nil || !strings.Contains(err.Error(), "only available to the owner") {
		t.Fatalf("an agent session reported a try: %v", err)
	}
}

func TestDeliverySubmitRejectsRepoContextMismatch(t *testing.T) {
	n, f := startDeliveryNodeWithConfig(t, func(cfg *Config) { cfg.Repo = deliveryTestRepoResolver() })
	_, wt := deliveryWorktree(t)
	lc, _ := helloDelivery(t, n, "repo-context", wt, "claude-opus-5-5")
	f.answer("policy.get", func(json.RawMessage) (any, error) { return protocol.PolicyGot{Project: "different"}, nil })
	_, err := lc.call(protocol.OpChangeSubmit, protocol.ChangeSubmitArgs{Branch: "feat/x", TargetBranch: "main"})
	if err == nil || !strings.Contains(err.Error(), "session's repo context") {
		t.Fatalf("submit mismatch: %v", err)
	}
	if len(f.frames(protocol.FrameChangeSubmit)) != 0 {
		t.Fatal("submitted from a different repo")
	}
}

func TestChangeSubmitCrossProjectCaller(t *testing.T) {
	n, f := startDeliveryNode(t)
	_, wt := deliveryWorktree(t)
	other := newRepo(t, "other")
	lc, sid := helloDelivery(t, n, "cross-caller", other, "model")
	head := gitHead(t, wt, "feat/x")
	f.answer(protocol.FrameChangeGet, func(json.RawMessage) (any, error) {
		return deliveryTestView(protocol.Change{ID: "ch_cross", Project: "demo", Caller: sid}), nil
	})
	f.answer("query.projects", func(json.RawMessage) (any, error) {
		return protocol.ProjectsResult{Projects: []protocol.ProjectView{{Name: "demo", Path: wt, NodeID: n.d.NodeID(), Source: protocol.SourceRegistered}}}, nil
	})
	f.answer(protocol.FrameChangeSubmit, func(raw json.RawMessage) (any, error) {
		var q protocol.ChangeSubmitRequest
		_ = json.Unmarshal(raw, &q)
		return protocol.ChangeSubmitResult{Change: deliveryTestView(protocol.Change{ID: q.ChangeID, Project: q.Project, HeadCommit: q.HeadCommit, Revision: 2})}, nil
	})
	res, err := lc.call(protocol.OpChangeSubmit, protocol.ChangeSubmitArgs{Change: "ch_cross", Branch: "feat/x", Commit: head})
	if err != nil {
		t.Fatal(err)
	}
	var got protocol.ChangeSubmitResult
	_ = json.Unmarshal(res, &got)
	if got.Change.Change.Revision != 2 || got.Change.Change.HeadCommit != head {
		t.Fatalf("result: %+v", got)
	}
	_, err = lc.call(protocol.OpChangeSubmit, protocol.ChangeSubmitArgs{Change: "ch_cross", Branch: "main", Commit: head})
	if err == nil || !strings.Contains(err.Error(), "not on branch") {
		t.Fatalf("off branch: %v", err)
	}
	_, err = lc.call(protocol.OpChangeSubmit, protocol.ChangeSubmitArgs{Project: "demo", Branch: "feat/x"})
	if err == nil {
		t.Fatal("new cross-project change accepted")
	}
	f.answer(protocol.FrameChangeGet, func(json.RawMessage) (any, error) {
		return deliveryTestView(protocol.Change{ID: "ch_cross", Project: "demo", Caller: "s_other"}), nil
	})
	_, err = lc.call(protocol.OpChangeSubmit, protocol.ChangeSubmitArgs{Change: "ch_cross", Project: "demo", Branch: "feat/x"})
	if err == nil {
		t.Fatal("non-caller accepted")
	}
}

// A session may submit the first change of a branch that a worker it started
// made in another project on this machine. The change is for that project. A
// branch of a worker that another session started is refused.
func TestChangeSubmitNewChangeForAStartedWorkersBranch(t *testing.T) {
	n, f := startDeliveryNode(t)
	repo, wt := deliveryWorktree(t)
	other := newRepo(t, "other")
	lc, sid := helloDelivery(t, n, "cross-worker-caller", other, "model")
	base := gitHead(t, repo, "main")
	gitIn(t, repo, "branch", "-q", "feat/y", base)
	mine := workerRow{ID: "w_mine", Harness: "pi", Project: "demo", Path: repo, Owner: sid, SessionID: "s_mine",
		StartToken: "t", StartedAt: time.Now(), LastActive: time.Now(), EndedReason: "finished",
		MainPath: repo, Worktree: wt, Branch: "feat/x", Base: base}
	theirs := workerRow{ID: "w_theirs", Harness: "pi", Project: "demo", Path: repo, Owner: "s_someone_else", SessionID: "s_theirs",
		StartToken: "t", StartedAt: time.Now(), LastActive: time.Now(), EndedReason: "finished",
		MainPath: repo, Branch: "feat/y", Base: base}
	for _, w := range []workerRow{mine, theirs} {
		if err := n.d.st.saveWorker(w); err != nil {
			t.Fatal(err)
		}
	}
	f.answer("query.projects", func(json.RawMessage) (any, error) {
		return protocol.ProjectsResult{Projects: []protocol.ProjectView{{Name: "demo", Path: repo, NodeID: n.d.NodeID(), Source: protocol.SourceRegistered}}}, nil
	})
	head := gitHead(t, wt, "feat/x")
	res, err := lc.call(protocol.OpChangeSubmit, protocol.ChangeSubmitArgs{Project: "demo", Branch: "feat/x"})
	if err != nil {
		t.Fatal(err)
	}
	var got protocol.ChangeSubmitResult
	if err := json.Unmarshal(res, &got); err != nil || got.Change.Change.Project != "demo" {
		t.Fatalf("result: %+v %v", got, err)
	}
	frames := f.frames(protocol.FrameChangeSubmit)
	var q protocol.ChangeSubmitRequest
	if len(frames) != 1 || json.Unmarshal(frames[0], &q) != nil {
		t.Fatalf("change.submit frames: %s", frames)
	}
	if q.SessionID != sid || q.Project != "demo" || q.Branch != "feat/x" || q.HeadCommit != head || q.ChangeID != "" {
		t.Fatalf("submit: %s", deliveryJSON(q))
	}
	_, err = lc.call(protocol.OpChangeSubmit, protocol.ChangeSubmitArgs{Project: "demo", Branch: "feat/y"})
	if err == nil || !strings.Contains(err.Error(), "not your session's project") {
		t.Fatalf("a branch of a worker another session started: %v", err)
	}
}

// The CTO has no agent session, so its step report goes through cto_op. It is
// sent for the CTO's own network session and never for another one.
func TestCTOStepReportOpReportsAsTheCTOSession(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	f := &fakeDeliveryGateway{sent: map[string][]json.RawMessage{}, answers: map[string]func(json.RawMessage) (any, error){}}
	f.answer(protocol.FrameStepReport, func(raw json.RawMessage) (any, error) {
		return protocol.StepReportResult{Change: deliveryTestView(protocol.Change{ID: "ch_1"})}, nil
	})
	w := startClaudeNodeWith(t, g, WorkerSettings{}, func(c *Config) { c.testGatewayCall = f.call })
	w.cli.mustCall("cto_send", map[string]string{"text": "start"})
	var cto string
	eventually(t, "the CTO has a network session", func() bool { cto = w.d.ctoSessionID(); return cto != "" })
	commit := strings.Repeat("a", 40)
	op := func(args map[string]any) error {
		raw, _ := json.Marshal(map[string]any{"method": "step_report", "args": args})
		_, err := w.d.runCTOTool(context.Background(), "cto_op", raw)
		return err
	}
	if err := op(map[string]any{"change": "ch_1", "step": "review", "result": "pass", "commit": commit, "fields": map[string]string{"findings_open": "0"}, "note": "CTO method review: pass"}); err != nil {
		t.Fatal(err)
	}
	frames := f.frames(protocol.FrameStepReport)
	if len(frames) != 1 {
		t.Fatalf("report frames: %d", len(frames))
	}
	var sent protocol.StepReportRequest
	if err := json.Unmarshal(frames[0], &sent); err != nil || sent.SessionID != cto || sent.DoneBy != "" || sent.Step != protocol.StepReview || sent.Note == "" {
		t.Fatalf("CTO report: %+v, %v", sent, err)
	}
	if err := op(map[string]any{"change": "ch_1", "step": "review", "result": "pass", "commit": commit, "done_by": "s_other"}); err == nil {
		t.Fatal("the CTO reported for another session")
	}
	if n := len(f.frames(protocol.FrameStepReport)); n != 1 {
		t.Fatalf("a refused CTO report reached the gateway: %d frames", n)
	}
}

// bigStepReportResult is a step.report answer shaped like a real one: a change
// with its done list, a full hand-back check output, notes and signals.
func bigStepReportResult(q protocol.StepReportRequest) protocol.StepReportResult {
	done := make([]string, 8)
	for i := range done {
		done[i] = fmt.Sprintf("outcome %d: %s", i, strings.Repeat("the worker can check this by itself ", 4))
	}
	c := protocol.Change{ID: q.ChangeID, Project: "demo", Branch: "agent-net/w_1", HeadCommit: q.Commit, Revision: 2,
		Origin: protocol.ChangeOrigin{Kind: protocol.OriginWorker, SessionID: "s_w"}, State: protocol.ChangeOpen, CreatedAt: 1,
		Title: "A change with a long hand-back", Done: done}
	view := deliveryTestView(c)
	view.Next = []protocol.StepRef{{Step: protocol.StepReview}, {Step: protocol.StepTest}}
	view.HandbackCheck = &protocol.HandbackCheck{Status: protocol.HandbackCheckPassed, DurationMS: 1000, OutputTail: strings.Repeat("ok  \tgithub.com/example/pkg\t0.123s\n", 120)}
	for _, st := range []string{protocol.StepAccept, protocol.StepReview, protocol.StepTest} {
		view.Evidence = append(view.Evidence, protocol.Evidence{ChangeID: c.ID, Revision: 1, StepRef: protocol.StepRef{Step: st}, Result: protocol.StepResultPass,
			Commit: q.Commit, By: "s_caller", Note: strings.Repeat("read the diff and ran the tests ", 40), At: 2})
	}
	ev := protocol.Evidence{ChangeID: c.ID, Revision: 2, StepRef: q.StepRef, Result: q.Result, Commit: q.Commit, By: q.SessionID, Note: q.Note, At: 3}
	return protocol.StepReportResult{Evidence: ev, Change: view}
}

// agent_step_report answers with where the change stands, not the whole
// change: one verify batch cost about 337k tokens with the full reply.
func TestStepReportReplyIsShort(t *testing.T) {
	t.Parallel()
	n, f := startDeliveryNode(t)
	_, wt := deliveryWorktree(t)
	lc, _ := helloDelivery(t, n, "short-reporter", wt, "claude-opus-5-5")
	commit := gitHead(t, wt, "HEAD")
	var full int
	f.answer(protocol.FrameStepReport, func(raw json.RawMessage) (any, error) {
		var q protocol.StepReportRequest
		_ = json.Unmarshal(raw, &q)
		res := bigStepReportResult(q)
		b, _ := json.Marshal(res)
		full = len(b)
		return res, nil
	})
	raw := lc.mustCall(protocol.OpStepReport, protocol.StepReportArgs{Change: "ch_1", StepRef: protocol.StepRef{Step: protocol.StepAccept},
		Result: protocol.StepResultPass, Commit: commit, Note: "read the diff"})
	t.Logf("agent_step_report reply: %d bytes before (full change), %d bytes after", full, len(raw))
	if len(raw) > 1024 {
		t.Fatalf("reply is %d bytes: %s", len(raw), raw)
	}
	for _, leaked := range []string{"output_tail", "outcome 0", "read the diff and ran", "handback_check"} {
		if strings.Contains(string(raw), leaked) {
			t.Fatalf("reply carries %q: %s", leaked, raw)
		}
	}
	var out protocol.StepReportReply
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out.Change != "ch_1" || out.Step != "accept" || out.Result != protocol.StepResultPass || out.ChangeState != protocol.ChangeOpen {
		t.Fatalf("reply: %+v", out)
	}
}

// A batch reports several steps in one call. A refused report carries its
// error and does not stop the ones after it.
func TestStepReportBatch(t *testing.T) {
	t.Parallel()
	n, f := startDeliveryNode(t)
	_, wt := deliveryWorktree(t)
	lc, _ := helloDelivery(t, n, "batch-reporter", wt, "claude-opus-5-5")
	commit := gitHead(t, wt, "HEAD")
	f.answer(protocol.FrameStepReport, func(raw json.RawMessage) (any, error) {
		var q protocol.StepReportRequest
		_ = json.Unmarshal(raw, &q)
		return bigStepReportResult(q), nil
	})
	item := func(change, step, commit string) protocol.StepReportItem {
		return protocol.StepReportItem{Change: change, StepRef: protocol.StepRef{Step: step}, Result: protocol.StepResultPass, Commit: commit}
	}
	raw := lc.mustCall(protocol.OpStepReport, protocol.StepReportArgs{Reports: []protocol.StepReportItem{
		item("ch_1", protocol.StepAccept, commit), item("ch_2", protocol.StepAccept, "short"), item("ch_3", protocol.StepReview, commit)}})
	var out protocol.StepReportReply
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Reports) != 3 || out.Reports[0].Change != "ch_1" || out.Reports[2].Change != "ch_3" || out.Reports[0].Error != "" || out.Reports[2].Error != "" {
		t.Fatalf("batch reply: %s", raw)
	}
	if !strings.Contains(out.Reports[1].Error, "commit") {
		t.Fatalf("the report with a short commit was not refused: %+v", out.Reports[1])
	}
	if got := f.frames(protocol.FrameStepReport); len(got) != 2 {
		t.Fatalf("%d reports reached the gateway, want 2", len(got))
	}
	if _, err := lc.call(protocol.OpStepReport, protocol.StepReportArgs{Change: "ch_1", Reports: []protocol.StepReportItem{item("ch_2", protocol.StepAccept, commit)}}); err == nil {
		t.Fatal("a call with both a single report and a batch was accepted")
	}
}
