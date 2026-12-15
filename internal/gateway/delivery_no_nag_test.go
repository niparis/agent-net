package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A ready step task is handed out once. A later pass, long after the old
// reminder interval, sends nothing more, and the open task stays for its owner.
func TestReadyStepTaskIsSentOnce(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	callerNeedsSharedPipeline(t, r)
	c := r.submit(r.a, r.workerSubmit("feature/once", commitA)).Change.Change
	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTaskBatches()

	before := r.inbox(r.caller)
	if len(before) != 1 || !strings.Contains(before[0], c.ID) {
		t.Fatalf("the caller got %q, want one step task for %s", before, c.ID)
	}
	r.clk.advance(3 * time.Hour)
	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTaskBatches()
	after := r.inbox(r.caller)
	if len(after) != len(before) {
		t.Fatalf("a later pass added messages: %q, then %q", before, after)
	}
	t.Logf("caller inbox after two passes three hours apart:\n%s", strings.Join(after, "\n---\n"))
	var open int
	if err := r.s.db.QueryRow(`SELECT COUNT(*) FROM delivery_step_tasks WHERE change_id=? AND claimed_by=''`, c.ID).Scan(&open); err != nil {
		t.Fatal(err)
	}
	if open == 0 {
		t.Fatal("the task left the queue")
	}
}

// A waiting report is accepted and records nothing: the step keeps its task, no
// snooze state is written, and the step still reads as ready.
func TestWaitingReportRecordsNothing(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	callerNeedsSharedPipeline(t, r)
	c := mergedChange(t, r, "feature/waiting", true)
	ref := protocol.StepRef{Step: protocol.StepVerify, AfterMerge: true}
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: c.ID, StepRef: releaseRef, Result: protocol.StepResultPass, Commit: c.MergedCommit})
	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTaskBatches()

	res, err := r.report(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: c.ID, StepRef: ref,
		Result: protocol.StepResultWaiting, Commit: c.MergedCommit, Note: "the default branch is red"})
	if err != nil {
		t.Fatalf("a waiting report was refused: %v", err)
	}
	if res.Evidence.Result != protocol.StepResultWaiting || res.Evidence.StepRef != ref {
		t.Fatalf("reply evidence = %+v, want the waiting result for %s", res.Evidence, ref)
	}
	var stored int
	if err := r.s.db.QueryRow(`SELECT COUNT(*) FROM delivery_evidence WHERE change_id=? AND result=?`, c.ID, protocol.StepResultWaiting).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 0 {
		t.Fatalf("the waiting report stored %d evidence rows", stored)
	}
	var waitingAt int64
	if err := r.s.db.QueryRow(`SELECT waiting_at FROM delivery_step_tasks WHERE change_id=? AND step='verify' AND after_merge=1`, c.ID).Scan(&waitingAt); err != nil {
		t.Fatal(err)
	}
	if waitingAt != 0 {
		t.Fatalf("the waiting report wrote waiting_at=%d", waitingAt)
	}
	var live int
	if err := r.s.db.QueryRow(`SELECT COUNT(*) FROM `+stepNoticesSQL+` d JOIN messages m ON m.id=d.message_id
		WHERE d.change_id=? AND d.step='verify' AND m.state<>'expired'`, c.ID).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live == 0 {
		t.Fatal("the waiting report retired the step task notice")
	}
	for _, st := range res.Change.Steps {
		if st.StepRef == ref && strings.Contains(st.Note, "waiting on") {
			t.Fatalf("the step reads as a snooze: %q", st.Note)
		}
	}
	t.Logf("waiting reply: step %s, result %s\nstep note: %q", res.Evidence.StepRef.String(), res.Evidence.Result, stepNote(res.Change, ref))
}

// stepNote is the note a change view shows for one step.
func stepNote(v protocol.ChangeView, ref protocol.StepRef) string {
	for _, st := range v.Steps {
		if st.StepRef == ref {
			return st.Note
		}
	}
	return ""
}
