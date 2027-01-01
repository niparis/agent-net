package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A complete hand-back sends its push and its change record on their own
// time, and a record that fails on a timeout is sent again.

// submitTimesOutOnce makes the first change.submit fail on a deadline and
// answers the later ones as the fake does.
func submitTimesOutOnce(f *fakeDeliveryGateway) {
	f.mu.Lock()
	answer := f.answers[protocol.FrameChangeSubmit]
	f.mu.Unlock()
	var calls atomic.Int32
	f.answer(protocol.FrameChangeSubmit, func(raw json.RawMessage) (any, error) {
		if calls.Add(1) == 1 {
			return nil, context.DeadlineExceeded
		}
		return answer(raw)
	})
}

// outboxByKind returns the queued notices by kind: the hand-back's own notice,
// the push retry's and the record retry's. It also returns how many messages
// are queued.
func outboxByKind(t *testing.T, d *Daemon) (map[string]protocol.MsgSend, int) {
	t.Helper()
	queued, err := d.st.outbox()
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]protocol.MsgSend{}
	for _, q := range queued {
		switch {
		case strings.HasPrefix(q.msg.IdempotencyKey, handbackPushNoticeKeyPrefix):
			kinds["push"] = q.msg
		case strings.HasPrefix(q.msg.IdempotencyKey, handbackRecordNoticeKeyPrefix):
			kinds["record"] = q.msg
		default:
			kinds["hand-back"] = q.msg
		}
	}
	return kinds, len(queued)
}

// The first push uses up its half of the limit while origin holds it, as a
// loaded machine's push can. It is not cut off: it is still running when the
// hand-back stops waiting for it. The record still gets its own full limit, so
// the change is recorded, and the push lands once origin lets it.
func TestCompleteHandbackRecordHasItsOwnTimeAfterASlowPush(t *testing.T) {
	d, f, w, repo, wt := workerPushRig(t, "feat/x")
	if err := os.WriteFile(filepath.Join(wt, "slow.txt"), []byte("slow\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, wt, "add", "slow.txt")
	gitIn(t, wt, "commit", "-q", "-m", "work behind a slow push")
	head := gitHead(t, wt, w.branch)
	// The push gets half of this limit, one second, and origin holds it past
	// that. The record then waits 1.4 seconds: more than what is left of a
	// shared limit, less than a limit of its own.
	d.cfg.testDeliveryRecordTimeout = 2 * time.Second
	open, _ := originPushGate(t, repo)
	d.cfg.testGatewayCall = func(ctx context.Context, typ string, params any) (json.RawMessage, bool, error) {
		if typ == protocol.FrameChangeSubmit {
			select {
			case <-ctx.Done():
				return nil, true, ctx.Err()
			case <-time.After(1400 * time.Millisecond):
			}
		}
		return f.call(ctx, typ, params)
	}

	notice := handBack(t, d, w, handbackDone)
	if !strings.Contains(notice, "still running") || strings.Contains(notice, "failed") {
		t.Fatalf("the push is not reported as still running in this setup:\n%s", notice)
	}
	if strings.Contains(notice, "context deadline exceeded") {
		t.Errorf("the record ran out of time although it had its own:\n%s", notice)
	}
	if !strings.Contains(notice, "change: ch_1") {
		t.Errorf("notice does not name the recorded change:\n%s", notice)
	}
	if q := submitted(t, f); q.HeadCommit != head {
		t.Errorf("submitted head %s, want %s", q.HeadCommit, head)
	}
	open()
	eventually(t, "the held push reaches origin", func() bool {
		return gitRemoteHead(t, repo, w.branch) == head
	})
	landed := waitRetryNotice(t, d)
	requireRetryNoticeForCaller(t, w, landed)
	if !strings.Contains(landed.Body, "status: done") {
		t.Errorf("the push landed but the notice does not say so:\n%s", landed.Body)
	}
}

// A record that fails on a timeout after the push failed: the push retry is
// still started, the branch reaches origin, and the record is sent again.
func TestHandbackPushRetryStartsWhenTheRecordFails(t *testing.T) {
	delays := []time.Duration{10 * time.Millisecond}
	d, f, w, repo, wt, pushes := handbackPushRetryRig(t, 1, delays)
	head := gitHead(t, wt, w.branch)
	submitTimesOutOnce(f)

	if _, err := d.handbackFlow(context.Background(), w, handbackDone, "", "", "", false, nil, nil); err != nil {
		t.Fatalf("hand-back: %v", err)
	}
	var kinds map[string]protocol.MsgSend
	eventually(t, "the hand-back, push retry and record retry notices", func() bool {
		var n int
		kinds, n = outboxByKind(t, d)
		return n == 3
	})
	notice := kinds["hand-back"].Body
	if !strings.Contains(notice, wantFirstPushRetryNotice) || !strings.Contains(notice, "retrying the change record") {
		t.Fatalf("the hand-back notice does not say the push and the record are retried:\n%s", notice)
	}
	eventually(t, "the retried push reaches origin", func() bool {
		return gitRemoteHead(t, repo, w.branch) == head
	})
	if got := pushes(); got != 2 {
		t.Errorf("push attempts = %d, want the refused first push and one retry", got)
	}
	requireRetryNoticeForCaller(t, w, kinds["push"])
	if !strings.Contains(kinds["push"].Body, w.branch) || strings.Contains(kinds["push"].Body, "status: failed") {
		t.Errorf("push retry notice does not report the branch on origin:\n%s", kinds["push"].Body)
	}
	requireRetryNoticeForCaller(t, w, kinds["record"])
	if !strings.Contains(kinds["record"].Body, "change ch_1") || !strings.Contains(kinds["record"].Body, "after a retry") {
		t.Errorf("record retry notice does not name the recorded change:\n%s", kinds["record"].Body)
	}
	if got := len(f.frames(protocol.FrameChangeSubmit)); got != 2 {
		t.Errorf("change.submit frames = %d, want the timed out submit and its retry", got)
	}
}

// The gateway stores a submit, and its answer never reaches the daemon. The
// retry finds the stored change, so there is one change at revision 1.
func TestHandbackRecordRetryRecordsOneChangeAfterAStoredTimeout(t *testing.T) {
	var d *Daemon
	var submits atomic.Int32
	var lost, inner atomic.Bool
	c, _, repo := deliveryHandbackNode(t, func(cfg *Config) {
		// The retry waits long enough for the hand-back's own notice to go first.
		cfg.testHandbackPushRetryDelays = []time.Duration{300 * time.Millisecond}
		cfg.testGatewayCall = func(ctx context.Context, typ string, params any) (json.RawMessage, bool, error) {
			if typ != protocol.FrameChangeSubmit || inner.Load() {
				return nil, false, nil
			}
			submits.Add(1)
			if lost.Swap(true) {
				return nil, false, nil
			}
			// The inner call goes to the real gateway, which stores the change.
			inner.Store(true)
			_, _ = d.call(ctx, typ, params)
			inner.Store(false)
			return nil, true, context.DeadlineExceeded
		}
	})
	d = c.d
	caller, callerID := deliveryCaller(t, c)
	res := startDeliveryWorker(t, c, caller, callerID, protocol.WorkerStartRequest{Model: "sonnet", Project: "shop", Harness: "claude",
		Title: "Stored then lost", Task: "FAKE:dirty FAKE:handback", Isolation: protocol.IsolationWorktree})

	n := handbackNotice(t, c, callerID, res.SessionID)
	if !strings.Contains(n.Body, "\ndelivery record: ") || !strings.Contains(n.Body, "retrying the change record") {
		t.Errorf("notice does not say the record is retried:\n%s", n.Body)
	}
	var recorded protocol.Message
	eventually(t, "the record retry notice", func() bool {
		for _, m := range c.messagesOf(t, callerID) {
			if m.From == res.SessionID && strings.Contains(m.Body, "after a retry") {
				recorded = m
				return true
			}
		}
		return false
	})
	if got := submits.Load(); got != 2 {
		t.Errorf("change.submit calls = %d, want the timed out submit and its retry", got)
	}
	changes := findChanges(t, caller, protocol.ChangesFindArgs{})
	if len(changes.Items) != 1 {
		t.Fatalf("changes = %d, want exactly one", len(changes.Items))
	}
	ch := changes.Items[0].Change
	head := gitOutT(t, repo, "rev-parse", res.Branch)
	if ch.Revision != 1 || ch.HeadCommit != head || ch.Branch != res.Branch {
		t.Errorf("change %+v, want branch %s at %s as revision 1", ch, res.Branch, head)
	}
	if !strings.Contains(recorded.Body, ch.ID) {
		t.Errorf("record retry notice does not name change %s:\n%s", ch.ID, recorded.Body)
	}
}

// Only a timeout or a gateway's own request for a retry is sent again. A
// refusal, a lost link and a cancelled hand-back are not.
func TestRetryableRecordErrorOnlyForTransientFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "deadline", err: context.DeadlineExceeded, want: true},
		{name: "gateway did not answer", err: errGatewayTimeout, want: true},
		{name: "gateway asked for a retry", err: retryableRemote{RemoteError("busy")}, want: true},
		{name: "refusal", err: RemoteError("branch feat/x already holds open change ch_9"), want: false},
		{name: "link down", err: errNotConnected, want: false},
		{name: "cancelled", err: context.Canceled, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := retryableRecordError(tc.err); got != tc.want {
				t.Errorf("retryableRecordError(%v) = %t, want %t", tc.err, got, tc.want)
			}
		})
	}
}

// Without a retry schedule a failed record is not said to be retried.
func TestHandbackRecordFailureClaimsNoRetryWithoutOne(t *testing.T) {
	w, _, _ := leftoverWorker(t)
	d, f := handbackRecordDaemon(t)
	f.answer(protocol.FrameChangeSubmit, func(json.RawMessage) (any, error) {
		return nil, context.DeadlineExceeded
	})

	notice := handBack(t, d, w, handbackDone)
	if !strings.Contains(notice, "delivery record: context deadline exceeded") {
		t.Errorf("notice lacks the record failure:\n%s", notice)
	}
	if strings.Contains(notice, "retrying") {
		t.Errorf("notice says a retry is coming, but none is scheduled:\n%s", notice)
	}
}

// A gateway refusal repeats on a second try, so it is not retried and the
// notice does not say it is.
func TestHandbackRecordRefusalIsNotRetried(t *testing.T) {
	w, _, _ := leftoverWorker(t)
	d, f := handbackRecordDaemon(t)
	d.cfg.testHandbackPushRetryDelays = []time.Duration{10 * time.Millisecond}
	f.answer(protocol.FrameChangeSubmit, func(json.RawMessage) (any, error) {
		return nil, RemoteError("branch feat/x already holds open change ch_9")
	})

	notice := handBack(t, d, w, handbackDone)
	if !strings.Contains(notice, "delivery record: branch feat/x already holds open change ch_9") {
		t.Errorf("notice lacks the refusal:\n%s", notice)
	}
	if strings.Contains(notice, "retrying") {
		t.Errorf("notice says a retry is coming after a refusal:\n%s", notice)
	}
}

// The first submit times out and the gateway does not store it. The worker is
// continued, and the continued worker records a newer head on its own branch.
// The older retry is held until then. When it goes on, it must stop: the change
// stays at the newer head, with one change and no extra revision.
func TestStaleRecordRetryDoesNotPutAnOldHeadBack(t *testing.T) {
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	var timedOut atomic.Bool
	c, _, repo := deliveryHandbackNode(t, func(cfg *Config) {
		cfg.testHandbackPushRetryDelays = []time.Duration{10 * time.Millisecond}
		cfg.testRecordRetryHold = gate
		cfg.testGatewayCall = func(ctx context.Context, typ string, params any) (json.RawMessage, bool, error) {
			if typ != protocol.FrameChangeSubmit || timedOut.Swap(true) {
				return nil, false, nil
			}
			return nil, true, context.DeadlineExceeded
		}
	})
	t.Cleanup(release)
	caller, callerID := deliveryCaller(t, c)
	first := startDeliveryWorker(t, c, caller, callerID, protocol.WorkerStartRequest{Model: "sonnet", Project: "shop", Harness: "claude",
		Title: "Add the work file", Task: "FAKE:edit FAKE:handback", Isolation: protocol.IsolationWorktree})
	n := handbackNotice(t, c, callerID, first.SessionID)
	if !strings.Contains(n.Body, "retrying the change record") {
		t.Fatalf("the first hand-back does not hold a retry:\n%s", n.Body)
	}
	eventually(t, "the first worker ended", func() bool { return c.d.workerCount() == 0 })

	var next protocol.WorkerStartResult
	if err := json.Unmarshal(caller.mustCall("worker_start", protocol.WorkerStartRequest{Continue: first.SessionID,
		Task: "FAKE:newbranch FAKE:edit FAKE:handback"}), &next); err != nil || next.SessionID == "" {
		t.Fatalf("continue: %+v %v", next, err)
	}
	handbackNotice(t, c, callerID, next.SessionID)
	y := changeOnBranch(t, caller, "chore/pin")

	release()
	eventually(t, "the held retry stops", func() bool {
		return strings.Contains(strings.Join(c.logs.lines(), "\n"), "result=superseded")
	})
	changes := findChanges(t, caller, protocol.ChangesFindArgs{Project: "shop", State: protocol.ChangeListAny})
	head := gitOutT(t, repo, "rev-parse", "chore/pin")
	if len(changes.Items) != 1 || changes.Items[0].Change.ID != y.ID || y.HeadCommit != head || y.Revision != 1 {
		t.Errorf("changes after the stale retry: %+v, want only %s at %s as revision 1", changes.Items, y.ID, head)
	}
	for _, m := range c.messagesOf(t, callerID) {
		if m.From == first.SessionID && (strings.Contains(m.Body, "after a retry") || strings.Contains(m.Body, "was not recorded after")) {
			t.Errorf("the stale retry sent a notice:\n%s", m.Body)
		}
	}
}

// A lost gateway link during a retry is waited out like a timeout: the next
// attempt goes on, and the record lands once the gateway answers.
func TestHandbackRecordRetryWaitsOutALostLink(t *testing.T) {
	w, _, _ := leftoverWorker(t)
	d, f := handbackRecordDaemon(t)
	d.cfg.testHandbackPushRetryDelays = []time.Duration{10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond}
	f.mu.Lock()
	answer := f.answers[protocol.FrameChangeSubmit]
	f.mu.Unlock()
	var calls atomic.Int32
	f.answer(protocol.FrameChangeSubmit, func(raw json.RawMessage) (any, error) {
		switch calls.Add(1) {
		case 1:
			return nil, context.DeadlineExceeded
		case 2:
			return nil, errNotConnected
		}
		return answer(raw)
	})
	if _, err := d.handbackFlow(context.Background(), w, handbackDone, "", "", "", false, nil, nil); err != nil {
		t.Fatalf("hand-back: %v", err)
	}
	var kinds map[string]protocol.MsgSend
	eventually(t, "the hand-back and record notices", func() bool {
		var n int
		kinds, n = outboxByKind(t, d)
		return n == 2
	})
	if body := kinds["record"].Body; !strings.Contains(body, "after a retry") || !strings.Contains(body, "change ch_1") {
		t.Errorf("record notice does not say the change was recorded after a retry:\n%s", body)
	}
	if got := len(f.frames(protocol.FrameChangeSubmit)); got != 3 {
		t.Errorf("change.submit frames = %d, want the timed out submit, the lost link and the recorded retry", got)
	}
}

// Run 1 hands back partial with leftovers (no change recorded). The owner
// continues it by message. Run 2 hands back complete with new tracked and
// untracked leftovers and names the first commit in its report. The change must
// record and push the new commit, not the first one.
func TestPartialContinueNamedEarlierCommitRecordsAndPushesNewHead(t *testing.T) {
	c, _, repo := deliveryHandbackNode(t, func(cfg *Config) {
		cfg.testGatewayCall = func(ctx context.Context, typ string, params any) (json.RawMessage, bool, error) {
			if typ == protocol.FrameDeliveryNeedsPush {
				raw, err := json.Marshal(protocol.DeliveryNeedsPushResult{NeedsPush: true})
				return raw, true, err
			}
			return nil, false, nil
		}
	})
	withOrigin(t, repo)
	caller, callerID := deliveryCaller(t, c)
	res := startDeliveryWorker(t, c, caller, callerID, protocol.WorkerStartRequest{
		Model: "sonnet", Project: "shop", Harness: "claude",
		Title: "Partial then complete", Task: "FAKE:dirty FAKE:partial FAKE:handback",
		Isolation: protocol.IsolationWorktree, AutoContinue: autoContinueOff(),
	})
	handbackNotice(t, c, callerID, res.SessionID)
	eventually(t, "the first run ended", func() bool {
		row, ok, err := c.d.st.workerBySession(res.SessionID)
		return c.d.workerCount() == 0 && err == nil && ok && row.EndedReason == protocol.StopHandback
	})
	head1 := gitOutT(t, repo, "rev-parse", res.Branch)
	if row, ok, err := c.d.st.workerBySession(res.SessionID); err != nil || !ok || row.ChangeID != "" {
		t.Fatalf("after partial hand-back: row=%+v ok=%t err=%v, want empty ChangeID", row.ChangeID, ok, err)
	}
	if got := findChanges(t, caller, protocol.ChangesFindArgs{Project: "shop", State: protocol.ChangeListAny}); len(got.Items) != 0 {
		t.Fatalf("partial hand-back recorded a change: %+v", got.Items)
	}

	writeFiles(t, res.Worktree, map[string]string{"dirty.txt": "dirty v2\n", "extra.txt": "extra\n"})
	caller.mustCall("send", map[string]any{"to": res.SessionID, "body": "FAKE:namedhead FAKE:handback"})
	var notices []protocol.Message
	eventually(t, "the second hand-back", func() bool {
		notices = notices[:0]
		for _, m := range c.messagesOf(t, callerID) {
			if m.From == res.SessionID && strings.Contains(m.Body, protocol.ReportMarker) {
				notices = append(notices, m)
			}
		}
		return len(notices) >= 2
	})
	head2 := gitOutT(t, repo, "rev-parse", res.Branch)
	if head2 == head1 {
		t.Fatalf("the second hand-back did not commit the new leftovers (head stayed %s)", head1)
	}
	if files := gitOutT(t, repo, "diff-tree", "--no-commit-id", "--name-only", "-r", head2); !strings.Contains(files, "dirty.txt") || !strings.Contains(files, "extra.txt") {
		t.Fatalf("new commit %s holds %q, want dirty.txt and extra.txt", head2, files)
	}
	changes := findChanges(t, caller, protocol.ChangesFindArgs{Project: "shop", State: protocol.ChangeListAny})
	if len(changes.Items) != 1 {
		t.Fatalf("changes = %d, want exactly one", len(changes.Items))
	}
	ch := changes.Items[0].Change
	if ch.HeadCommit != head2 || ch.Revision != 1 || ch.Branch != res.Branch {
		t.Errorf("change %+v, want branch %s at %s as revision 1", ch, res.Branch, head2)
	}
	if remote := gitRemoteHead(t, repo, res.Branch); remote != head2 {
		t.Errorf("remote head = %s, want %s", remote, head2)
	}
}

// A complete hand-back's record times out, and the background retry records
// it after the worker ended. The stored row must hold that change ID (including
// after reopening the state DB), and resuming the worker with new work whose
// report names the earlier commit must record the new commit as revision 2 of
// the same change.
func TestResumedWorkerAfterRetriedRecordRevisesSameChange(t *testing.T) {
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	var timedOut atomic.Bool
	c, _, repo := deliveryHandbackNode(t, func(cfg *Config) {
		cfg.testHandbackPushRetryDelays = []time.Duration{10 * time.Millisecond}
		cfg.testRecordRetryHold = gate
		cfg.testGatewayCall = func(ctx context.Context, typ string, params any) (json.RawMessage, bool, error) {
			if typ != protocol.FrameChangeSubmit || timedOut.Swap(true) {
				return nil, false, nil
			}
			return nil, true, context.DeadlineExceeded
		}
	})
	t.Cleanup(release)
	caller, callerID := deliveryCaller(t, c)
	res := startDeliveryWorker(t, c, caller, callerID, protocol.WorkerStartRequest{
		Model: "sonnet", Project: "shop", Harness: "claude",
		Title: "Timeout then resume", Task: "FAKE:dirty FAKE:handback",
		Isolation: protocol.IsolationWorktree, AutoContinue: autoContinueOff(),
	})
	n := handbackNotice(t, c, callerID, res.SessionID)
	if !strings.Contains(n.Body, "retrying the change record") {
		t.Fatalf("first hand-back did not start a record retry:\n%s", n.Body)
	}
	eventually(t, "the first worker ended", func() bool {
		row, ok, err := c.d.st.workerBySession(res.SessionID)
		return c.d.workerCount() == 0 && err == nil && ok && row.EndedReason == protocol.StopHandback && row.Reported
	})
	head1 := gitOutT(t, repo, "rev-parse", res.Branch)

	release()
	eventually(t, "the record retry notice", func() bool {
		for _, m := range c.messagesOf(t, callerID) {
			if m.From == res.SessionID && strings.Contains(m.Body, "after a retry") {
				return true
			}
		}
		return false
	})
	first := findChanges(t, caller, protocol.ChangesFindArgs{Project: "shop", State: protocol.ChangeListAny})
	if len(first.Items) != 1 {
		t.Fatalf("changes after retry = %d, want 1", len(first.Items))
	}
	ch1 := first.Items[0].Change
	if ch1.HeadCommit != head1 || ch1.Revision != 1 {
		t.Fatalf("change after retry: %+v, want head %s revision 1", ch1, head1)
	}
	row, ok, err := c.d.st.workerBySession(res.SessionID)
	if err != nil || !ok {
		t.Fatalf("worker row after retry: ok=%t err=%v", ok, err)
	}
	if row.ChangeID != ch1.ID || row.EndedReason != protocol.StopHandback || !row.Resumable || !row.Reported {
		t.Fatalf("worker row after retry: change=%q ended=%q resumable=%t reported=%t, want %q handback true true",
			row.ChangeID, row.EndedReason, row.Resumable, row.Reported, ch1.ID)
	}
	reopened, err := openState(c.d.cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reopened.close() })
	rowAfterRestart, ok, err := reopened.workerBySession(res.SessionID)
	if err != nil || !ok || rowAfterRestart.ChangeID != ch1.ID {
		t.Fatalf("worker row after restart: change=%q ok=%t err=%v, want %q", rowAfterRestart.ChangeID, ok, err, ch1.ID)
	}

	writeFiles(t, res.Worktree, map[string]string{"dirty.txt": "dirty v2\n", "more.txt": "more\n"})
	caller.mustCall("send", map[string]any{"to": res.SessionID, "body": "FAKE:namedhead FAKE:handback"})
	var notices []protocol.Message
	eventually(t, "the second hand-back", func() bool {
		notices = notices[:0]
		for _, m := range c.messagesOf(t, callerID) {
			if m.From == res.SessionID && strings.Contains(m.Body, protocol.ReportMarker) {
				notices = append(notices, m)
			}
		}
		return len(notices) >= 2
	})
	head2 := gitOutT(t, repo, "rev-parse", res.Branch)
	if head2 == head1 {
		t.Fatalf("the resumed hand-back did not commit the new work (head stayed %s)", head1)
	}
	after := findChanges(t, caller, protocol.ChangesFindArgs{Project: "shop", State: protocol.ChangeListAny})
	if len(after.Items) != 1 {
		t.Fatalf("changes after resume = %+v, want only %s", after.Items, ch1.ID)
	}
	ch2 := after.Items[0].Change
	if ch2.ID != ch1.ID || ch2.HeadCommit != head2 || ch2.Revision != 2 {
		t.Errorf("change after resume: %+v, want %s at %s as revision 2", ch2, ch1.ID, head2)
	}
}

// A complete hand-back's record times out, and the background retry records
// it after the worker ended. Continuing it as a new worker must carry that
// change ID and record revision 2 of the same change.
func TestContinuedWorkerAfterRetriedRecordRevisesSameChange(t *testing.T) {
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	var timedOut atomic.Bool
	c, _, repo := deliveryHandbackNode(t, func(cfg *Config) {
		cfg.testHandbackPushRetryDelays = []time.Duration{10 * time.Millisecond}
		cfg.testRecordRetryHold = gate
		cfg.testGatewayCall = func(ctx context.Context, typ string, params any) (json.RawMessage, bool, error) {
			if typ != protocol.FrameChangeSubmit || timedOut.Swap(true) {
				return nil, false, nil
			}
			return nil, true, context.DeadlineExceeded
		}
	})
	t.Cleanup(release)
	caller, callerID := deliveryCaller(t, c)
	first := startDeliveryWorker(t, c, caller, callerID, protocol.WorkerStartRequest{
		Model: "sonnet", Project: "shop", Harness: "claude",
		Title: "Timeout then continue", Task: "FAKE:dirty FAKE:handback",
		Isolation: protocol.IsolationWorktree, AutoContinue: autoContinueOff(),
	})
	n := handbackNotice(t, c, callerID, first.SessionID)
	if !strings.Contains(n.Body, "retrying the change record") {
		t.Fatalf("first hand-back did not start a record retry:\n%s", n.Body)
	}
	eventually(t, "the first worker ended", func() bool {
		row, ok, err := c.d.st.workerBySession(first.SessionID)
		return c.d.workerCount() == 0 && err == nil && ok && row.EndedReason == protocol.StopHandback && row.Reported
	})
	release()
	eventually(t, "the record retry notice", func() bool {
		for _, m := range c.messagesOf(t, callerID) {
			if m.From == first.SessionID && strings.Contains(m.Body, "after a retry") {
				return true
			}
		}
		return false
	})
	initial := findChanges(t, caller, protocol.ChangesFindArgs{Project: "shop", State: protocol.ChangeListAny})
	if len(initial.Items) != 1 {
		t.Fatalf("changes after retry = %d, want 1", len(initial.Items))
	}
	ch1 := initial.Items[0].Change

	var next protocol.WorkerStartResult
	if err := json.Unmarshal(caller.mustCall("worker_start", protocol.WorkerStartRequest{
		Continue: first.SessionID, Task: "FAKE:edit FAKE:handback",
	}), &next); err != nil || next.SessionID == "" {
		t.Fatalf("continue: %+v %v", next, err)
	}
	handbackNotice(t, c, callerID, next.SessionID)
	row, ok, err := c.d.st.workerBySession(next.SessionID)
	if err != nil || !ok {
		t.Fatalf("continued worker row: ok=%t err=%v", ok, err)
	}
	head2 := gitOutT(t, repo, "rev-parse", row.Branch)
	after := findChanges(t, caller, protocol.ChangesFindArgs{Project: "shop", State: protocol.ChangeListAny})
	if len(after.Items) != 1 {
		t.Fatalf("changes after continue = %+v, want only %s", after.Items, ch1.ID)
	}
	ch2 := after.Items[0].Change
	if ch2.ID != ch1.ID || ch2.HeadCommit != head2 || ch2.Revision != 2 || row.ChangeID != ch1.ID {
		t.Errorf("change after continue: %+v row.ChangeID=%q, want %s at %s as revision 2", ch2, row.ChangeID, ch1.ID, head2)
	}
}
