package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestCoalesceSingleIsolatedTask(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	if err := r.s.AddNode("reviewer", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetDeliveryOwner(protocol.DeliveryOwnerSetRequest{Project: "demo", Step: "review", Node: "reviewer"}, "owner"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.AddNode("tester", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetDeliveryOwner(protocol.DeliveryOwnerSetRequest{Project: "demo", Step: "test", Node: "tester"}, "owner"); err != nil {
		t.Fatal(err)
	}

	// Single isolated change submitted.
	q := r.workerSubmit("feature/isolated", commitA)
	q.DiffStat = "main.go | 2 +-\n1 file changed, 1 insertion(+), 1 deletion(-)"
	res := r.submit(r.a, q)
	cid := res.Change.Change.ID

	r.g.dispatchStepTasks(context.Background())

	var n int
	if err := r.s.db.QueryRow(`SELECT count(DISTINCT message_id) FROM `+stepNoticesSQL+` WHERE session_id=?`, r.caller).Scan(&n); err != nil || n != 1 {
		t.Fatalf("message count=%d want=1 err=%v", n, err)
	}

	var body string
	if err := r.s.db.QueryRow(`SELECT body FROM messages WHERE id IN (SELECT message_id FROM `+stepNoticesSQL+` WHERE session_id=?)`, r.caller).Scan(&body); err != nil {
		t.Fatal(err)
	}

	// Single isolated task keeps today's full format.
	if !strings.HasPrefix(body, "[agent-net step task]\n") {
		t.Fatalf("expected single task prefix [agent-net step task], got: %s", body)
	}
	if !strings.Contains(body, cid) || !strings.Contains(body, "diff stat:") || !strings.Contains(body, "evidence:") {
		t.Fatalf("single task missing details: %s", body)
	}
	if !strings.HasSuffix(strings.TrimSpace(body), "Report with agent_step_report.") {
		t.Fatalf("single task does not end with the report line:\n%s", body)
	}
}

func TestCoalesceMixedBurstTwoRecipients(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	if err := r.s.AddNode("reviewer", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetDeliveryOwner(protocol.DeliveryOwnerSetRequest{Project: "demo", Step: "review", Node: "reviewer"}, "owner"); err != nil {
		t.Fatal(err)
	}

	// Give reviewer a session on node B
	sid, err := r.s.UpsertSession(r.b, protocol.SessionInfo{Harness: "claude", NativeID: "rev", Repo: protocol.RepoInfo{Project: "reviewer"}})
	if err != nil {
		t.Fatal(err)
	}

	// Submit changes directly to the store so the background dispatcher does
	// not run mid-setup before all caller and reviewer tasks are queued.
	for i := 0; i < 3; i++ {
		if _, err := r.s.SubmitChange(r.a, r.workerSubmit(fmt.Sprintf("feature/burst-caller-%d", i), commitA)); err != nil {
			t.Fatal(err)
		}
	}

	// Reviewer also gets tasks directly queued
	for i := 0; i < 3; i++ {
		changeID := fmt.Sprintf("ch_burst_rev_%d", i)
		branch := fmt.Sprintf("burst-rev-%d", i)
		if _, err := r.s.db.Exec(`INSERT INTO delivery_changes(id,project,machine,branch,target_branch,base_commit,head_commit,revision,origin,caller,title,difficulty,state,created_at,updated_at)
			VALUES(?,'demo',?,?,'main',?,?,1,'{"kind":"person"}',?,'burst',0,'open',1,1)`,
			changeID, r.a, branch, commitBase, commitA, r.caller); err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.db.Exec(`INSERT INTO delivery_step_tasks(change_id,revision,step,for_step,after_merge,owner_node,created_at)
			VALUES(?,1,'review','',0,'reviewer',1)`, changeID); err != nil {
			t.Fatal(err)
		}
	}

	r.g.dispatchStepTasks(context.Background())

	checkRecipient := func(sessionID string, label string) {
		t.Helper()
		var n int
		if err := r.s.db.QueryRow(`SELECT count(DISTINCT message_id) FROM `+stepNoticesSQL+` WHERE session_id=?`, sessionID).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s message count=%d want=1 err=%v", label, n, err)
		}
		var body string
		if err := r.s.db.QueryRow(`SELECT body FROM messages WHERE id IN (SELECT message_id FROM `+stepNoticesSQL+` WHERE session_id=?)`, sessionID).Scan(&body); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(body, "[agent-net step tasks]\n") {
			t.Fatalf("%s expected batch header [agent-net step tasks], got: %s", label, body)
		}
		if !strings.HasSuffix(strings.TrimSpace(body), "Report with agent_step_report.") {
			t.Fatalf("%s batch does not end with the report line:\n%s", label, body)
		}
	}

	checkRecipient(r.caller, "caller")
	checkRecipient(sid, "reviewer")
}

func TestCoalesceBatchedTaskClaimAndReport(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	if err := r.s.AddNode("reviewer", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetDeliveryOwner(protocol.DeliveryOwnerSetRequest{Project: "demo", Step: "review", Node: "reviewer"}, "owner"); err != nil {
		t.Fatal(err)
	}

	// Create two tasks so they form a batch
	var cids []string
	for i := 0; i < 2; i++ {
		cids = append(cids, r.submit(r.a, r.workerSubmit(fmt.Sprintf("feature/claim-%d", i), commitA)).Change.Change.ID)
	}

	r.g.dispatchStepTasks(context.Background())

	var n int
	if err := r.s.db.QueryRow(`SELECT count(DISTINCT message_id) FROM `+stepNoticesSQL+` WHERE session_id=?`, r.caller).Scan(&n); err != nil || n != 1 {
		t.Fatalf("expected 1 batch message, got %d", n)
	}

	// Claim task 0
	claimRes, err := r.s.ClaimStep(r.a, protocol.StepClaimRequest{
		SessionID: r.caller,
		ChangeID:  cids[0],
		StepRef:   stepAccept,
		Commit:    commitA,
	})
	if err != nil || !claimRes.Claimed {
		t.Fatalf("ClaimStep failed: res=%+v err=%v", claimRes, err)
	}

	// Report task 0
	repRes, err := r.report(r.a, protocol.StepReportRequest{
		SessionID: r.caller,
		ChangeID:  cids[0],
		StepRef:   stepAccept,
		Result:    protocol.StepResultPass,
		Commit:    commitA,
	})
	if err != nil {
		t.Fatalf("ReportStep failed: %v", err)
	}
	if repRes.Evidence.Result != protocol.StepResultPass {
		t.Fatalf("unexpected evidence result: %s", repRes.Evidence.Result)
	}
}

func TestCoalesceWakeOnDemandOnceForRetiredOwner(t *testing.T) {
	r := newDeliveryRig(t)
	// The caller's agent has no other live session, so waking the caller is the way.
	r.moveToAgent(r.caller, "caller-agent")
	if err := r.s.AddNode("reviewer", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetDeliveryOwner(protocol.DeliveryOwnerSetRequest{Project: "demo", Step: "review", Node: "reviewer"}, "owner"); err != nil {
		t.Fatal(err)
	}

	resetTestConns(r.g)
	wakes := make(chan string, 10)
	fakeOwnerNode(t, r.g, r.a, func(h protocol.Header, raw []byte) error {
		if h.Type == protocol.FrameSessionWake {
			var p struct {
				SessionID string `json:"session_id"`
			}
			if err := json.Unmarshal(raw, &p); err == nil {
				wakes <- p.SessionID
			}
		}
		return nil
	})

	if err := r.s.SetSessionOffline(r.a, r.caller); err != nil {
		t.Fatal(err)
	}

	// Submit multiple changes while caller is offline
	for i := 0; i < 3; i++ {
		r.submit(r.a, r.workerSubmit(fmt.Sprintf("feature/wake-test-%d", i), commitA))
	}

	select {
	case id := <-wakes:
		if id != r.caller {
			t.Fatalf("woke %s, want %s", id, r.caller)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("offline caller was not woken")
	}

	// Make sure no extra wakes were sent
	select {
	case id := <-wakes:
		t.Fatalf("extra wake sent for %s", id)
	case <-time.After(100 * time.Millisecond):
	}
}

// callerThroughCI submits one change as the worker and reports every step
// before release, so release is ready for the caller.
func callerThroughCI(t *testing.T, r *deliveryRig, branch string) string {
	t.Helper()
	yes := true
	c := r.submit(r.a, r.workerSubmit(branch, commitA)).Change.Change
	r.mustReport(r.a, protocol.StepReportRequest{
		SessionID: r.caller, ChangeID: c.ID, StepRef: stepAccept, Result: "pass", Commit: commitA,
	})
	r.mustReport(r.a, protocol.StepReportRequest{
		SessionID: r.caller, ChangeID: c.ID, StepRef: protocol.StepRef{Step: "test"}, Result: "pass", Commit: commitA, Fields: map[string]string{"suite": "full"},
	})
	r.mustReport(r.a, protocol.StepReportRequest{
		SessionID: r.caller, ChangeID: c.ID, StepRef: protocol.StepRef{Step: "merge"}, Result: "pass", Commit: commitA, Fields: map[string]string{"merged_commit": commitMerged}, MergeContainsHead: &yes,
	})
	r.mustReport(r.a, protocol.StepReportRequest{
		SessionID: r.caller, ChangeID: c.ID, StepRef: protocol.StepRef{Step: "test", AfterMerge: true}, Result: "pass", Commit: commitMerged, Fields: map[string]string{"suite": "full"},
	})
	return c.ID
}

// reportCallerRelease reports the after-merge release step of cid, which makes
// its verify step ready. It reports through the store, not the gateway handler:
// the handler wakes the background dispatcher, and a pass that runs between two
// reports sends the verify tasks it sees and cuts the burst in two. The test
// runs the pass by hand once the burst is in.
func reportCallerRelease(t *testing.T, r *deliveryRig, cid string) {
	t.Helper()
	if _, err := r.s.ReportStep(r.a, protocol.StepReportRequest{
		SessionID: r.caller, ChangeID: cid, StepRef: protocol.StepRef{Step: "release", AfterMerge: true}, Result: "pass", Commit: commitMerged,
	}); err != nil {
		t.Fatalf("report release of %s: %v", cid, err)
	}
}

// callerDeliveryEdges gives the caller the project's own test and merge steps.
func callerDeliveryEdges(t *testing.T, r *deliveryRig) {
	t.Helper()
	if _, err := r.s.db.Exec(`INSERT OR IGNORE INTO graph_edges(source,target,kind,mode,rule)
		VALUES('/delivery/caller','demo','tests','',''),('/delivery/caller','demo','merges','','')`); err != nil {
		t.Fatal(err)
	}
}

func TestCoalesce25ChangesReleaseThenVerifyGiveAtMostTwoMessages(t *testing.T) {
	r := newDeliveryRig(t)
	// No timer fires in this test: both bursts are flushed by hand so a slow
	// host or -race run cannot split a burst across quiet windows.
	r.g.stepTaskQuietWindow = time.Hour
	r.g.stepTaskBatchCap = 25
	defer r.g.flushStepTaskBatches()

	const numChanges = 25
	var changeIDs []string

	for i := 0; i < numChanges; i++ {
		changeIDs = append(changeIDs, callerThroughCI(t, r, fmt.Sprintf("feature/bulk-%d", i)))
	}

	// At this point, release is ready for all 25 changes.
	// Flush the release batch by hand.
	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTaskBatches()

	var msgsBeforeVerify int
	if err := r.s.db.QueryRow(`SELECT count(DISTINCT message_id) FROM `+stepNoticesSQL+` WHERE session_id=?`, r.caller).Scan(&msgsBeforeVerify); err != nil {
		t.Fatal(err)
	}

	// Now report release for all 25 changes, which makes verify ready for each change.
	for _, cid := range changeIDs {
		reportCallerRelease(t, r, cid)
	}

	// Flush the verify batch by hand.
	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTaskBatches()

	var totalMessages int
	if err := r.s.db.QueryRow(`SELECT count(DISTINCT message_id) FROM `+stepNoticesSQL+` WHERE session_id=?`, r.caller).Scan(&totalMessages); err != nil {
		t.Fatal(err)
	}

	if totalMessages > 2 {
		t.Fatalf("expected at most 2 messages for 25 changes passing release then verify, got %d (before verify: %d)", totalMessages, msgsBeforeVerify)
	}
}

func TestCoalesce25CallerVerifyTasksWithCallerDeliveryEdgeGiveOneBatch(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	// No timer fires in this test: both bursts are flushed by hand. A timer
	// that fires inside a burst sends the tasks it has and puts the rest in a
	// second batch, and on a loaded host a report can be more than a quiet
	// window apart. The batching itself is what this test checks.
	r.g.stepTaskQuietWindow = time.Hour
	r.g.stepTaskBatchCap = 25

	callerNeedsSharedPipeline(t, r)
	callerDeliveryEdges(t, r)

	const numChanges = 25
	var changeIDs []string

	for i := 0; i < numChanges; i++ {
		changeIDs = append(changeIDs, callerThroughCI(t, r, fmt.Sprintf("feature/caller-edge-%d", i)))
	}

	// Send the prior batches (e.g. release tasks) now. Nothing wakes the
	// dispatcher after this, so no background pass is pending.
	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTaskBatches()
	r.g.delivery().SwapDispatchRuns()

	// Now report release for all 25 changes, making verify ready for all of them.
	for _, cid := range changeIDs {
		reportCallerRelease(t, r, cid)
	}
	if n := r.g.delivery().SwapDispatchRuns(); n != 0 {
		t.Fatalf("%d dispatcher passes ran inside the burst: a pass there sends the tasks it sees and cuts the batch", n)
	}

	// One hand pass sees all 25 tasks at once. Flush by hand in case anything is
	// still waiting, so no wall-clock wait decides the result.
	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTaskBatches()

	var verifyMessages int
	if err := r.s.db.QueryRow(`SELECT count(DISTINCT message_id) FROM `+stepNoticesSQL+` WHERE session_id=? AND step='verify'`, r.caller).Scan(&verifyMessages); err != nil {
		t.Fatal(err)
	}

	// All 25 tasks must be in the first message: a batch cut in two would
	// show here at once, before its second half is sent.
	var covered int
	if err := r.s.db.QueryRow(`SELECT count(DISTINCT change_id) FROM `+stepNoticesSQL+` WHERE session_id=? AND step='verify'`, r.caller).Scan(&covered); err != nil {
		t.Fatal(err)
	}
	if verifyMessages != 1 || covered != numChanges {
		t.Fatalf("expected 1 batch message for 25 caller verify tasks with caller delivery edge, got %d messages covering %d changes", verifyMessages, covered)
	}

	var body string
	if err := r.s.db.QueryRow(`SELECT body FROM messages WHERE id IN (SELECT message_id FROM `+stepNoticesSQL+` WHERE session_id=? AND step='verify')`, r.caller).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(body, "[agent-net step tasks]\n") {
		t.Fatalf("expected batch prefix [agent-net step tasks], got %s", body)
	}
}

// The release notice of a burst is one message linked to every release task,
// so it expires when the last release is reported, and the caller then has no
// live step notice. A dispatcher pass that takes its tasks before that report
// and looks for a live notice after it sends the verify tasks it saw at once,
// and the one that came after goes in a second message. This is the split the
// burst test below must never see, so it reports through the store: no report
// wakes the background dispatcher, and only the hand pass runs. Here the
// expiry is done by hand at the point where such a pass would see it.
func TestCoalesceVerifyPassWithoutLiveNoticeSendsTheTasksItSawAtOnce(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	r.g.stepTaskQuietWindow = time.Hour
	r.g.stepTaskBatchCap = 25
	defer r.g.flushStepTaskBatches()
	callerNeedsSharedPipeline(t, r)
	callerDeliveryEdges(t, r)

	const numChanges = 25
	var changeIDs []string
	for i := 0; i < numChanges; i++ {
		changeIDs = append(changeIDs, callerThroughCI(t, r, fmt.Sprintf("feature/no-notice-%d", i)))
	}
	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTaskBatches()

	for _, cid := range changeIDs[:numChanges-1] {
		reportCallerRelease(t, r, cid)
	}
	// The expiry that the last release report causes, before that report.
	if _, err := r.s.db.Exec(`UPDATE messages SET state='expired' WHERE recipient=? AND idem_key GLOB 'step_*'`, r.caller); err != nil {
		t.Fatal(err)
	}
	r.g.dispatchStepTasks(context.Background())
	reportCallerRelease(t, r, changeIDs[numChanges-1])
	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTaskBatches()

	var verifyMessages int
	if err := r.s.db.QueryRow(`SELECT count(DISTINCT message_id) FROM `+stepNoticesSQL+` WHERE session_id=? AND step='verify'`, r.caller).Scan(&verifyMessages); err != nil {
		t.Fatal(err)
	}
	if verifyMessages != 2 {
		t.Fatalf("expected the 24 tasks the pass saw and the last one in 2 verify messages, got %d", verifyMessages)
	}
}

// A quiet-window timer that fired just before a new task re-armed the batch
// still runs its callback. That stale callback must not send the batch: the
// task that just joined has not had its quiet window, and sending would cut
// one burst into two notices.
func TestCoalesceStaleQuietTimerDoesNotCutTheBurst(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	r.g.stepTaskQuietWindow = time.Hour // no real timer fires in this test
	r.g.stepTaskBatchCap = 25
	defer r.g.flushStepTaskBatches()
	if err := r.s.AddNode("reviewer", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetDeliveryOwner(protocol.DeliveryOwnerSetRequest{Project: "demo", Step: "review", Node: "reviewer"}, "owner"); err != nil {
		t.Fatal(err)
	}

	// The first notice is sent at once, so the session counts as recent and
	// the next tasks wait in a batch.
	ctx := context.Background()
	r.submit(r.a, r.workerSubmit("feature/stale-0", commitA))
	r.g.dispatchStepTasks(ctx)
	r.submit(r.a, r.workerSubmit("feature/stale-1", commitA))
	r.g.dispatchStepTasks(ctx)
	armed := func() (gen uint64, waiting int) { return r.g.pendingStepBatch(r.caller) }
	stale, waiting := armed()
	if stale == 0 || waiting == 0 {
		t.Fatalf("after two submits: timer gen %d, %d waiting; want an armed batch", stale, waiting)
	}
	r.submit(r.a, r.workerSubmit("feature/stale-2", commitA))
	r.g.dispatchStepTasks(ctx)
	current, grown := armed()
	if current == stale || grown <= waiting {
		t.Fatalf("after three submits: timer gen %d (was %d), %d waiting (was %d); want a re-armed, larger batch", current, stale, grown, waiting)
	}
	count := func() int {
		var n int
		if err := r.s.db.QueryRow(`SELECT count(DISTINCT message_id) FROM `+stepNoticesSQL+` WHERE session_id=?`, r.caller).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := count()

	r.g.flushStepTasksArmed(r.caller, stale) // the timer that was re-armed
	if _, left := armed(); left != grown || count() != before {
		t.Fatalf("a stale timer sent the batch: %d waiting (was %d), %d messages (was %d)", left, grown, count(), before)
	}
	r.g.flushStepTasksArmed(r.caller, current) // the timer that is armed
	if _, left := armed(); left != 0 || count() != before+1 {
		t.Fatalf("the armed timer did not send one batch: %d waiting, %d messages (was %d)", left, count(), before)
	}
}
