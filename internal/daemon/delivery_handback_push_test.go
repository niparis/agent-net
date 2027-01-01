package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

const wantFirstPushRetryNotice = "first push to origin failed for the remote step owner; agent-net is retrying and will send a notice when the branch is on origin or the retries have failed"

func workerPushRig(t *testing.T, branch string) (*Daemon, *fakeDeliveryGateway, *worker, string, string) {
	t.Helper()
	w, repo, wt := leftoverWorker(t)
	if branch != "feat/x" {
		gitIn(t, wt, "branch", "-m", branch)
	}
	w.id, w.branch, w.mainPath = "w_x", branch, repo
	withOrigin(t, repo)
	gitIn(t, wt, "push", "-q", "origin", branch)
	gitIn(t, wt, "fetch", "-q", "origin")
	d, f := handbackRecordDaemon(t)
	f.answer(protocol.FrameDeliveryNeedsPush, func(json.RawMessage) (any, error) {
		return protocol.DeliveryNeedsPushResult{NeedsPush: true}, nil
	})
	return d, f, w, repo, wt
}

func rebaseWorkerBranch(t *testing.T, repo, wt, branch string) string {
	t.Helper()
	name := filepath.Join(repo, "base-change.txt")
	if err := os.WriteFile(name, []byte("base change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", "base-change.txt")
	gitIn(t, repo, "commit", "-q", "-m", "advance main")
	gitIn(t, wt, "rebase", "-q", "main")
	return gitHead(t, wt, branch)
}

func gitRemoteHead(t *testing.T, repo, branch string) string {
	t.Helper()
	origin := gitOutT(t, repo, "config", "--get", "remote.origin.url")
	return gitOutT(t, repo, "--git-dir="+origin, "rev-parse", "refs/heads/"+branch)
}

func TestHandbackPushRebasedAgentNetBranch(t *testing.T) {
	d, f, w, repo, wt := workerPushRig(t, "agent-net/w_x")
	old := gitOutT(t, wt, "rev-parse", "refs/remotes/origin/agent-net/w_x")
	head := rebaseWorkerBranch(t, repo, wt, w.branch)
	if head == old {
		t.Fatal("the rebase did not change the worker head")
	}

	notice := handBack(t, d, w, handbackDone)
	if got := gitRemoteHead(t, repo, "agent-net/w_x"); got != head {
		t.Errorf("origin has %s, want rebased head %s", got, head)
	}
	if strings.Contains(notice, wantFirstPushRetryNotice) {
		t.Errorf("notice reports a push problem:\n%s", notice)
	}
	if q := submitted(t, f); q.Branch != w.branch || q.HeadCommit != head {
		t.Errorf("submitted branch=%q head=%q, want %s at %s", q.Branch, q.HeadCommit, w.branch, head)
	}
}

func TestHandbackPushLeaseProtectsMovedAgentNetBranch(t *testing.T) {
	d, f, w, repo, wt := workerPushRig(t, "agent-net/w_x")
	tracked := gitOutT(t, wt, "rev-parse", "refs/remotes/origin/agent-net/w_x")
	head := rebaseWorkerBranch(t, repo, wt, w.branch)
	remoteHead := moveOriginBranch(t, repo, "agent-net/w_x")
	if remoteHead == tracked || gitOutT(t, wt, "rev-parse", "refs/remotes/origin/agent-net/w_x") != tracked {
		t.Fatal("the concurrent push did not move origin beyond the daemon's tracked head")
	}

	notice := handBack(t, d, w, handbackDone)
	if got := gitRemoteHead(t, repo, "agent-net/w_x"); got != remoteHead {
		t.Errorf("the concurrent origin head was replaced: got %s, want %s (rebased local head %s)", got, remoteHead, head)
	}
	if !strings.Contains(notice, wantFirstPushRetryNotice) {
		t.Errorf("notice does not report the rejected push and retry:\n%s", notice)
	}
	if q := submitted(t, f); q.HeadCommit != head {
		t.Errorf("submitted head %s, want local rebased head %s", q.HeadCommit, head)
	}
}

func TestHandbackPushDoesNotForceOtherOrDefaultBranches(t *testing.T) {
	for _, branch := range []string{"release/x", "main"} {
		t.Run(branch, func(t *testing.T) {
			var d *Daemon
			var f *fakeDeliveryGateway
			var w *worker
			var repo, wt string
			if branch == "main" {
				w, repo, wt = leftoverWorker(t)
				wt, w.worktree, w.branch = repo, repo, branch
				w.id = "w_x"
				withOrigin(t, repo)
				gitIn(t, repo, "push", "-q", "origin", "main")
				gitIn(t, repo, "fetch", "-q", "origin")
				d, f = handbackRecordDaemon(t)
				f.answer(protocol.FrameDeliveryNeedsPush, func(json.RawMessage) (any, error) {
					return protocol.DeliveryNeedsPushResult{NeedsPush: true}, nil
				})
			} else {
				d, f, w, repo, wt = workerPushRig(t, branch)
			}
			var tracked string
			if branch == "main" {
				if err := os.WriteFile(filepath.Join(wt, "main-change.txt"), []byte("first\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				gitIn(t, wt, "add", "main-change.txt")
				gitIn(t, wt, "commit", "-q", "-m", "main change")
				gitIn(t, wt, "push", "-q", "origin", "main")
				gitIn(t, wt, "fetch", "-q", "origin")
				tracked = gitOutT(t, wt, "rev-parse", "refs/remotes/origin/main")
				gitIn(t, wt, "commit", "--amend", "-q", "-m", "rewritten main change")
			} else {
				tracked = gitOutT(t, wt, "rev-parse", "refs/remotes/origin/"+branch)
				rebaseWorkerBranch(t, repo, wt, branch)
			}
			localHead := gitHead(t, wt, branch)
			if localHead == tracked {
				t.Fatal("setup did not diverge local and remote branch heads")
			}

			notice := handBack(t, d, w, handbackDone)
			if branch == "main" {
				if q := submitted(t, f); q.BaseCommit != w.base {
					t.Errorf("default branch base = %s, want worker start %s", q.BaseCommit, w.base)
				}
			}
			if got := gitRemoteHead(t, repo, branch); got != tracked {
				t.Errorf("origin branch moved to %s, want unchanged %s", got, tracked)
			}
			if !strings.Contains(notice, wantFirstPushRetryNotice) {
				t.Errorf("notice does not report the rejected push and retry:\n%s", notice)
			}
		})
	}
}

// originPushHook makes origin's pre-receive hook record every push attempt and
// refuse the first rejectThrough attempts. A 1 means the first push fails and
// later ones succeed. It returns the number of attempts so far.
func originPushHook(t *testing.T, repo string, rejectThrough int) func() int {
	t.Helper()
	origin := gitOutT(t, repo, "config", "--get", "remote.origin.url")
	counter := filepath.Join(t.TempDir(), "pushes")
	hook := filepath.Join(origin, "hooks", "pre-receive")
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"echo push >> " + testShellQuote(counter) + "\n" +
		"n=$(wc -l < " + testShellQuote(counter) + " | tr -d ' ')\n" +
		"if [ \"$n\" -le " + strconv.Itoa(rejectThrough) + " ]; then\n" +
		"  echo 'push refused by test hook' >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"exit 0\n"
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return func() int {
		data, err := os.ReadFile(counter)
		if err != nil {
			return 0
		}
		return strings.Count(string(data), "\n")
	}
}

func handbackPushRetryRig(t *testing.T, rejectThrough int, delays []time.Duration) (*Daemon, *fakeDeliveryGateway, *worker, string, string, func() int) {
	t.Helper()
	d, f, w, repo, wt := workerPushRig(t, "feat/x")
	// A new commit beyond the pushed origin head makes the hand-back push run.
	if err := os.WriteFile(filepath.Join(wt, "retry.txt"), []byte("retry\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, wt, "add", "retry.txt")
	gitIn(t, wt, "commit", "-q", "-m", "retry work")
	pushes := originPushHook(t, repo, rejectThrough)
	d.cfg.testHandbackPushRetryDelays = delays
	return d, f, w, repo, wt, pushes
}

func handBackRetryNotice(t *testing.T, d *Daemon, w *worker, req protocol.WorkerHandbackRequest) string {
	t.Helper()
	if _, err := d.handbackFlow(context.Background(), w, req, "", "", "", false, nil, nil); err != nil {
		t.Fatalf("hand-back: %v", err)
	}
	queued, err := d.st.outbox()
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range queued {
		if !strings.HasPrefix(q.msg.IdempotencyKey, handbackPushNoticeKeyPrefix) {
			return q.msg.Body
		}
	}
	t.Fatal("the hand-back notice is not in the outbox")
	return ""
}

func waitRetryNotice(t *testing.T, d *Daemon) protocol.MsgSend {
	t.Helper()
	eventually(t, "the retry notice in the outbox", func() bool {
		queued, err := d.st.outbox()
		return err == nil && len(queued) == 2
	})
	queued, err := d.st.outbox()
	if err != nil {
		t.Fatal(err)
	}
	var retry protocol.MsgSend
	found := 0
	for _, q := range queued {
		if strings.HasPrefix(q.msg.IdempotencyKey, handbackPushNoticeKeyPrefix) {
			retry, found = q.msg, found+1
		}
	}
	if len(queued) != 2 || found != 1 {
		t.Fatalf("outbox has %d messages and %d retry notices, want the hand-back notice and one retry notice", len(queued), found)
	}
	return retry
}

func requireRetryNoticeForCaller(t *testing.T, w *worker, msg protocol.MsgSend) {
	t.Helper()
	if msg.Recipient != w.owner {
		t.Errorf("retry notice goes to %q, want the caller %q", msg.Recipient, w.owner)
	}
	if msg.Sender != w.sessionID || !msg.WorkerNotice {
		t.Errorf("retry notice sender=%q worker_notice=%t, want the worker session and a worker notice", msg.Sender, msg.WorkerNotice)
	}
}

func TestHandbackPushRetryLandsBranchAndSendsOneNotice(t *testing.T) {
	delays := []time.Duration{10 * time.Millisecond, 10 * time.Millisecond}
	d, _, w, repo, wt, pushes := handbackPushRetryRig(t, 1, delays)
	head := gitHead(t, wt, w.branch)

	notice := handBackRetryNotice(t, d, w, handbackDone)
	if !strings.Contains(notice, wantFirstPushRetryNotice) {
		t.Fatalf("the hand-back notice did not report the refused push and retry:\n%s", notice)
	}
	eventually(t, "the retried push reaches origin", func() bool {
		return gitRemoteHead(t, repo, w.branch) == head
	})
	retry := waitRetryNotice(t, d)
	requireRetryNoticeForCaller(t, w, retry)
	if !strings.Contains(retry.Body, w.branch) || !strings.Contains(retry.Body, shortHash(head)) ||
		!strings.Contains(retry.Body, "remote step owner") || strings.Contains(retry.Body, "status: failed") {
		t.Errorf("retry success notice does not name the branch, head and remote step owner:\n%s", retry.Body)
	}
	if got := pushes(); got != 2 {
		t.Errorf("push attempts = %d, want the refused first push and one retry", got)
	}
	if retry.Recipient == w.sessionID {
		t.Error("the retry notice went to the worker session and would start a new turn")
	}
}

func TestHandbackPushRetrySeesHeadAlreadyOnOriginWithoutPushing(t *testing.T) {
	d, _, w, repo, wt, pushes := handbackPushRetryRig(t, 1, []time.Duration{})
	head := gitHead(t, wt, w.branch)

	handBackRetryNotice(t, d, w, handbackDone)
	if got := pushes(); got != 1 {
		t.Fatalf("setup push attempts = %d, want 1", got)
	}
	origin := gitOutT(t, repo, "config", "--get", "remote.origin.url")
	// Put the head on origin as if the refused push had completed there.
	hook := filepath.Join(origin, "hooks", "pre-receive")
	hookOff := hook + ".off"
	if err := os.Rename(hook, hookOff); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "push", "-q", origin, head+":refs/heads/"+w.branch)
	if err := os.Rename(hookOff, hook); err != nil {
		t.Fatal(err)
	}

	d.cfg.testHandbackPushRetryDelays = []time.Duration{0}
	d.retryHandbackPush(context.Background(), w, handbackPushJob{dir: wt, branch: w.branch, head: head, changeID: "ch_1"})
	if got := pushes(); got != 1 {
		t.Errorf("push attempts = %d, want no push when origin already has the head", got)
	}
	retry := waitRetryNotice(t, d)
	requireRetryNoticeForCaller(t, w, retry)
	if !strings.Contains(retry.Body, w.branch) || !strings.Contains(retry.Body, shortHash(head)) || strings.Contains(retry.Body, "status: failed") {
		t.Errorf("retry success notice does not name the branch and head:\n%s", retry.Body)
	}
}

func TestHandbackPushRetryStopsAfterLastRetryAndSendsOneNotice(t *testing.T) {
	delays := []time.Duration{10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond}
	d, _, w, repo, wt, pushes := handbackPushRetryRig(t, 99, delays)
	head := gitHead(t, wt, w.branch)

	notice := handBackRetryNotice(t, d, w, handbackDone)
	if !strings.Contains(notice, wantFirstPushRetryNotice) {
		t.Fatalf("the hand-back notice did not report the refused push and retry:\n%s", notice)
	}
	retry := waitRetryNotice(t, d)
	requireRetryNoticeForCaller(t, w, retry)
	if !strings.Contains(retry.Body, "status: failed") || !strings.Contains(retry.Body, w.branch) ||
		!strings.Contains(retry.Body, "could not push") {
		t.Errorf("retry failure notice does not report the failed branch push:\n%s", retry.Body)
	}
	if got := pushes(); got != 1+len(delays) {
		t.Errorf("push attempts = %d, want the first push and %d retries", got, len(delays))
	}
	if got := gitRemoteHead(t, repo, w.branch); got == head {
		t.Error("the branch reached origin despite the refused pushes")
	}
	if retry.Recipient == w.sessionID {
		t.Error("the retry notice went to the worker session and would start a new turn")
	}
}

func TestHandbackPushesBranchWhenNeedsPushCheckErrors(t *testing.T) {
	d, f, w, repo, wt := workerPushRig(t, "feat/x")
	if err := os.WriteFile(filepath.Join(wt, "checked.txt"), []byte("checked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, wt, "add", "checked.txt")
	gitIn(t, wt, "commit", "-q", "-m", "work after check error")
	head := gitHead(t, wt, w.branch)
	f.answer(protocol.FrameDeliveryNeedsPush, func(json.RawMessage) (any, error) {
		return nil, context.DeadlineExceeded
	})

	notice := handBack(t, d, w, handbackDone)
	if got := gitRemoteHead(t, repo, w.branch); got != head {
		t.Errorf("origin has %s, want head %s", got, head)
	}
	if strings.Contains(notice, wantFirstPushRetryNotice) ||
		strings.Contains(notice, "could not check whether a remote step owner needs the branch") {
		t.Errorf("notice reports a delivery problem:\n%s", notice)
	}
	if q := submitted(t, f); q.Branch != w.branch || q.HeadCommit != head {
		t.Errorf("submitted branch=%q head=%q, want %s at %s", q.Branch, q.HeadCommit, w.branch, head)
	}
}

func TestHandbackPushRetryWhenNeedsPushCheckErrors(t *testing.T) {
	delays := []time.Duration{10 * time.Millisecond}
	d, f, w, repo, wt, pushes := handbackPushRetryRig(t, 1, delays)
	f.answer(protocol.FrameDeliveryNeedsPush, func(json.RawMessage) (any, error) {
		return nil, context.DeadlineExceeded
	})
	head := gitHead(t, wt, w.branch)

	notice := handBackRetryNotice(t, d, w, handbackDone)
	if !strings.Contains(notice, wantFirstPushRetryNotice) {
		t.Fatalf("the hand-back notice did not report the refused push and retry:\n%s", notice)
	}
	eventually(t, "the retried push reaches origin", func() bool {
		return gitRemoteHead(t, repo, w.branch) == head
	})
	retry := waitRetryNotice(t, d)
	requireRetryNoticeForCaller(t, w, retry)
	if got := pushes(); got != 2 {
		t.Errorf("push attempts = %d, want the refused first push and one retry", got)
	}
}

func TestBlockedHandbackSavesAndPushesBranchWithoutForce(t *testing.T) {
	// Reproduce a blocked hand-back whose worktree has uncommitted edits and
	// whose branch does not exist on origin yet.
	repo, wt := deliveryWorktree(t)
	base := gitHead(t, repo, "main")
	gitIn(t, wt, "reset", "-q", "--hard", base)
	gitIn(t, wt, "branch", "-m", "agent-net/w_blocked")
	withOrigin(t, repo)
	w := &worker{
		id: "w_blocked", worktree: wt, branch: "agent-net/w_blocked", base: base,
		owner: "s_owner", sessionID: "s_worker", project: "demo", title: "Blocked work",
		difficultyUsed: "normal",
	}
	if err := os.WriteFile(filepath.Join(wt, "wip.txt"), []byte("saved work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d, f := handbackRecordDaemon(t)
	f.answer(protocol.FrameDeliveryNeedsPush, func(json.RawMessage) (any, error) {
		return protocol.DeliveryNeedsPushResult{NeedsPush: true}, nil
	})

	notice := handBack(t, d, w, protocol.WorkerHandbackRequest{Status: protocol.StatusBlocked, Report: "blocked on upstream"})
	head := gitHead(t, wt, w.branch)
	if head == base {
		t.Fatal("blocked hand-back did not save uncommitted edits as a commit")
	}
	if got := gitRemoteHead(t, repo, w.branch); got != head {
		t.Errorf("origin has %s for %s, want saved head %s", got, w.branch, head)
	}
	if !strings.Contains(notice, "pushed to origin branch "+w.branch) {
		t.Errorf("notice does not say the branch was pushed to origin:\n%s", notice)
	}
	if len(f.frames(protocol.FrameChangeSubmit)) != 0 {
		t.Errorf("blocked hand-back recorded a delivery change: %s", f.frames(protocol.FrameChangeSubmit))
	}
}

func TestBlockedHandbackDoesNotForceMovedOriginBranch(t *testing.T) {
	d, f, w, repo, wt := workerPushRig(t, "agent-net/w_x")
	oldRemote := gitOutT(t, wt, "rev-parse", "refs/remotes/origin/agent-net/w_x")
	head := rebaseWorkerBranch(t, repo, wt, w.branch)
	if head == oldRemote {
		t.Fatal("the rebase did not diverge from origin")
	}

	notice := handBack(t, d, w, protocol.WorkerHandbackRequest{Status: protocol.StatusBlocked, Report: "blocked after rebase"})
	if got := gitRemoteHead(t, repo, w.branch); got != oldRemote {
		t.Errorf("blocked hand-back force-pushed origin to %s, want unchanged %s", got, oldRemote)
	}
	if !strings.Contains(notice, wantFirstPushRetryNotice) || !strings.Contains(notice, w.branch) {
		t.Errorf("notice does not report the refused push, retry and branch:\n%s", notice)
	}
	if len(f.frames(protocol.FrameChangeSubmit)) != 0 {
		t.Errorf("blocked hand-back recorded a delivery change: %s", f.frames(protocol.FrameChangeSubmit))
	}
}

func TestHandbackPushFailureLogsRedactedError(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  protocol.WorkerHandbackRequest
	}{
		{name: "complete", req: handbackDone},
		{name: "blocked", req: protocol.WorkerHandbackRequest{Status: protocol.StatusBlocked, Report: "blocked"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _, w, repo, wt := workerPushRig(t, "feat/x")
			if err := os.WriteFile(filepath.Join(wt, "logtest.txt"), []byte("log\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			gitIn(t, wt, "add", "logtest.txt")
			gitIn(t, wt, "commit", "-q", "-m", "work for push error log")
			origin := gitOutT(t, repo, "config", "--get", "remote.origin.url")
			hook := filepath.Join(origin, "hooks", "pre-receive")
			if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
				t.Fatal(err)
			}
			script := "#!/bin/sh\necho 'push refused for https://alice:hunter2secret@example.com/org/repo.git' >&2\nexit 1\n"
			if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			d.log = log.New(&logs, "", 0)

			notice := handBack(t, d, w, tc.req)
			if !strings.Contains(notice, wantFirstPushRetryNotice) {
				t.Errorf("notice does not say agent-net is retrying:\n%s", notice)
			}
			got := logs.String()
			if !strings.Contains(got, "worker.handback_push ") || !strings.Contains(got, "result=failed") || !strings.Contains(got, "error=") {
				t.Fatalf("daemon log missing failed push error:\n%s", got)
			}
			if !strings.Contains(got, "push refused") {
				t.Errorf("daemon log missing git error detail:\n%s", got)
			}
			if strings.Contains(got, "hunter2secret") {
				t.Errorf("daemon log leaked credential:\n%s", got)
			}
		})
	}
}

func TestBlockedHandbackSkipsPushWithoutCommitsBeyondBase(t *testing.T) {
	repo, wt := deliveryWorktree(t)
	base := gitHead(t, repo, "main")
	gitIn(t, wt, "reset", "-q", "--hard", base)
	gitIn(t, wt, "branch", "-m", "agent-net/w_clean")
	withOrigin(t, repo)
	w := &worker{
		id: "w_clean", worktree: wt, branch: "agent-net/w_clean", base: base,
		owner: "s_owner", sessionID: "s_worker", project: "demo", title: "No edits",
		difficultyUsed: "normal",
	}
	d, f := handbackRecordDaemon(t)
	f.answer(protocol.FrameDeliveryNeedsPush, func(json.RawMessage) (any, error) {
		return protocol.DeliveryNeedsPushResult{NeedsPush: true}, nil
	})

	notice := handBack(t, d, w, protocol.WorkerHandbackRequest{Status: protocol.StatusBlocked, Report: "nothing changed"})
	if out := gitOutT(t, wt, "ls-remote", "--heads", "origin", "refs/heads/"+w.branch); out != "" {
		t.Errorf("clean blocked hand-back pushed branch to origin: %q", out)
	}
	if strings.Contains(notice, "pushed to origin branch") {
		t.Errorf("notice claims a push happened:\n%s", notice)
	}
}

// moveOriginBranch pushes a commit from another clone to origin's branch. It
// returns the new head, so origin no longer holds the head the daemon tracked.
func moveOriginBranch(t *testing.T, repo, branch string) string {
	t.Helper()
	origin := gitOutT(t, repo, "config", "--get", "remote.origin.url")
	external := filepath.Join(t.TempDir(), "external")
	gitIn(t, repo, "clone", "-q", origin, external)
	gitIn(t, external, "checkout", "-q", "-b", "remote-move", "origin/"+branch)
	if err := os.WriteFile(filepath.Join(external, "remote-only.txt"), []byte("remote\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, external, "add", "remote-only.txt")
	gitIn(t, external, "commit", "-q", "-m", "remote move")
	gitIn(t, external, "push", "-q", "origin", "HEAD:refs/heads/"+branch)
	return gitHead(t, external, "HEAD")
}

// originPushGate makes origin's pre-receive hook hold every push until open is
// called. It counts the push attempts, as originPushHook does. The hold ends on
// its own after about 15 seconds, so a failed test leaves no push running.
func originPushGate(t *testing.T, repo string) (open func(), pushes func() int) {
	t.Helper()
	origin := gitOutT(t, repo, "config", "--get", "remote.origin.url")
	counter := filepath.Join(t.TempDir(), "pushes")
	gate := filepath.Join(t.TempDir(), "gate")
	hook := filepath.Join(origin, "hooks", "pre-receive")
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"echo push >> " + testShellQuote(counter) + "\n" +
		"i=0\n" +
		"while [ ! -f " + testShellQuote(gate) + " ] && [ $i -lt 150 ]; do sleep 0.1; i=$((i+1)); done\n" +
		"exit 0\n"
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	open = func() {
		if err := os.WriteFile(gate, nil, 0o644); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(open)
	pushes = func() int {
		data, err := os.ReadFile(counter)
		if err != nil {
			return 0
		}
		return strings.Count(string(data), "\n")
	}
	return open, pushes
}

// A push still running when the hand-back stops waiting for it is not killed.
// The hand-back goes out with its change, the push lands when origin lets it,
// and one landed notice follows. No notice says the push failed.
func TestHandbackPushStillRunningIsNotKilledAndLandsOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  protocol.WorkerHandbackRequest
	}{
		{name: "complete", req: handbackDone},
		{name: "blocked", req: protocol.WorkerHandbackRequest{Status: protocol.StatusBlocked, Report: "blocked"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _, w, repo, wt := workerPushRig(t, "feat/x")
			if err := os.WriteFile(filepath.Join(wt, "slow.txt"), []byte("slow\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			gitIn(t, wt, "add", "slow.txt")
			gitIn(t, wt, "commit", "-q", "-m", "work the origin hook holds")
			head := gitHead(t, wt, w.branch)
			open, pushes := originPushGate(t, repo)
			// The hand-back waits half of this budget for the push.
			d.cfg.testDeliveryRecordTimeout = time.Second
			// A retry that started beside the held push would push again.
			d.cfg.testHandbackPushRetryDelays = []time.Duration{time.Millisecond}

			notice := handBack(t, d, w, tc.req)
			if !strings.Contains(notice, "still running") || strings.Contains(notice, "failed") || strings.Contains(notice, wantFirstPushRetryNotice) {
				t.Errorf("notice does not say the push is still running:\n%s", notice)
			}
			if got := gitRemoteHead(t, repo, w.branch); got == head {
				t.Fatal("origin has the new head before the held push could land")
			}
			open()
			eventually(t, "the held push reaches origin", func() bool {
				return gitRemoteHead(t, repo, w.branch) == head
			})
			landed := waitRetryNotice(t, d)
			requireRetryNoticeForCaller(t, w, landed)
			if !strings.Contains(landed.Body, "status: done") || !strings.Contains(landed.Body, w.branch) || !strings.Contains(landed.Body, shortHash(head)) {
				t.Errorf("landed notice does not name the branch and head:\n%s", landed.Body)
			}
			if got := pushes(); got != 1 {
				t.Errorf("push attempts = %d, want the one held push", got)
			}
		})
	}
}

// The retry runs from the project's main repository, so a worktree folder that
// is removed before the retry's delay ends does not stop the retry.
func TestHandbackPushRetryLandsAfterWorktreeFolderIsRemoved(t *testing.T) {
	d, _, w, repo, wt, pushes := handbackPushRetryRig(t, 1, []time.Duration{time.Second})
	head := gitHead(t, wt, w.branch)

	notice := handBackRetryNotice(t, d, w, handbackDone)
	if !strings.Contains(notice, wantFirstPushRetryNotice) {
		t.Fatalf("the hand-back notice did not report the refused push and retry:\n%s", notice)
	}
	// Cleanup removes the worktree folder before the retry's delay ends.
	gitIn(t, repo, "worktree", "remove", "--force", wt)
	eventually(t, "the retried push reaches origin", func() bool {
		return gitRemoteHead(t, repo, w.branch) == head
	})
	retry := waitRetryNotice(t, d)
	requireRetryNoticeForCaller(t, w, retry)
	if !strings.Contains(retry.Body, "status: done") || strings.Contains(retry.Body, "could not push") {
		t.Errorf("retry notice does not report the landed branch:\n%s", retry.Body)
	}
	if got := pushes(); got != 2 {
		t.Errorf("push attempts = %d, want the refused first push and one retry", got)
	}
}

// A retry from the main repository keeps the force-with-lease rule: a branch
// that someone else moved on origin is not replaced.
func TestHandbackPushRetryFromMainRepoKeepsLease(t *testing.T) {
	d, _, w, repo, wt := workerPushRig(t, "agent-net/w_x")
	tracked := gitOutT(t, repo, "rev-parse", "refs/remotes/origin/agent-net/w_x")
	head := rebaseWorkerBranch(t, repo, wt, w.branch)
	remoteHead := moveOriginBranch(t, repo, w.branch)
	d.cfg.testHandbackPushRetryDelays = []time.Duration{0}
	job := handbackPushJob{dir: repo, branch: w.branch, head: head, tracked: tracked, lease: true}

	d.retryHandbackPush(context.Background(), w, job)
	if got := gitRemoteHead(t, repo, w.branch); got != remoteHead {
		t.Errorf("the concurrent origin head was replaced: got %s, want %s (rebased local head %s)", got, remoteHead, head)
	}
	queued, err := d.st.outbox()
	if err != nil || len(queued) != 1 {
		t.Fatalf("outbox: %d messages, err %v; want one failure notice", len(queued), err)
	}
	if body := queued[0].msg.Body; !strings.Contains(body, "status: failed") || !strings.Contains(body, "could not push") {
		t.Errorf("notice does not report the refused retry:\n%s", body)
	}
}

// Daemon stop ends a push that is still running, as it ends the retries today.
// The push does not land and no notice goes out after the stop.
func TestHandbackPushStopEndsRunningPushCleanly(t *testing.T) {
	d, _, w, repo, wt := workerPushRig(t, "feat/x")
	if err := os.WriteFile(filepath.Join(wt, "stop.txt"), []byte("stop\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, wt, "add", "stop.txt")
	gitIn(t, wt, "commit", "-q", "-m", "work the stop interrupts")
	head := gitHead(t, wt, w.branch)
	originPushGate(t, repo)
	d.cfg.testDeliveryRecordTimeout = time.Second
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	d.workerStreamCtx = ctx

	notice := handBack(t, d, w, handbackDone)
	if !strings.Contains(notice, "still running") {
		t.Fatalf("the hand-back did not leave the push running:\n%s", notice)
	}
	stop()
	idle := make(chan struct{})
	go func() {
		d.bg.Wait()
		close(idle)
	}()
	select {
	case <-idle:
	case <-time.After(scaled(10 * time.Second)):
		t.Fatal("background work did not end after the daemon stopped")
	}
	if got := gitRemoteHead(t, repo, w.branch); got == head {
		t.Error("the push landed after the daemon stopped")
	}
	queued, err := d.st.outbox()
	if err != nil || len(queued) != 1 {
		t.Errorf("outbox: %d messages, err %v; a notice went out after the daemon stopped", len(queued), err)
	}
}
