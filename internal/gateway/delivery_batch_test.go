package gateway

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A merge queue may test one tip for many changes. When a change's own full
// test named the commit the queue merged at its tip, the same run is that
// change's post-merge test: the gateway records the step, so the merger does
// not report a second CI that never ran.
func TestBatchTipMergeRecordsThePostMergeTest(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	id := r.submit(r.a, r.workerSubmit("agent-net/w_1", commitA)).Change.Change.ID
	yes := true
	pass := func(ref protocol.StepRef, commit string, fields map[string]string) protocol.Change {
		t.Helper()
		return r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: id, StepRef: ref, Result: protocol.StepResultPass, Commit: commit, Fields: fields, MergeContainsHead: &yes}).Change.Change
	}
	pass(stepAccept, commitA, nil)
	pass(protocol.StepRef{Step: protocol.StepReview}, commitA, nil)
	pass(protocol.StepRef{Step: protocol.StepTest}, commitA, map[string]string{
		protocol.FieldSuite:        protocol.SuiteFull,
		protocol.FieldRun:          "https://ci.example/run/42",
		protocol.FieldTestedCommit: commitMerged,
	})
	c := pass(protocol.StepRef{Step: protocol.StepMerge}, commitA, map[string]string{protocol.FieldMergedCommit: commitMerged})
	if c.State != protocol.ChangeMerged {
		t.Fatalf("after merge the change is %s", c.State)
	}
	var auto *protocol.Evidence
	for i, e := range r.get(id).Evidence {
		if e.Step == protocol.StepTest && e.AfterMerge && e.Commit == commitMerged {
			auto = &r.get(id).Evidence[i]
		}
	}
	if auto == nil {
		t.Fatal("the post-merge test was not recorded from the tested batch tip")
	}
	if auto.Result != protocol.StepResultPass || auto.Fields[protocol.FieldSuite] != protocol.SuiteFull ||
		auto.Fields[protocol.FieldRun] != "https://ci.example/run/42" {
		t.Fatalf("the recorded post-merge test: %+v", auto)
	}
	if !strings.Contains(auto.Note, "batch tip") {
		t.Errorf("the note does not say where the result came from: %q", auto.Note)
	}
}

// A merge commit that the CI run did not test records nothing: the post-merge
// test step stays unchanged and waits for its own report.
func TestMergeOtherThanTheTestedTipRecordsNoPostMergeTest(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	id := r.submit(r.a, r.workerSubmit("agent-net/w_1", commitA)).Change.Change.ID
	yes := true
	pass := func(ref protocol.StepRef, commit string, fields map[string]string) protocol.Change {
		t.Helper()
		return r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: id, StepRef: ref, Result: protocol.StepResultPass, Commit: commit, Fields: fields, MergeContainsHead: &yes}).Change.Change
	}
	pass(stepAccept, commitA, nil)
	pass(protocol.StepRef{Step: protocol.StepReview}, commitA, nil)
	pass(protocol.StepRef{Step: protocol.StepTest}, commitA, map[string]string{
		protocol.FieldSuite:        protocol.SuiteFull,
		protocol.FieldRun:          "https://ci.example/run/42",
		protocol.FieldTestedCommit: commitB,
	})
	pass(protocol.StepRef{Step: protocol.StepMerge}, commitA, map[string]string{protocol.FieldMergedCommit: commitMerged})
	for _, e := range r.get(id).Evidence {
		if e.Step == protocol.StepTest && e.AfterMerge && e.Commit == commitMerged {
			t.Fatalf("a post-merge test was recorded for an untested commit: %+v", e)
		}
	}
}

// A batch merges several changes with one CI run on the tip. Every change in
// the batch cites that run with the tip in tested_commit, so every change can
// take its after-merge test from the same run: no change waits for a second CI.
func TestBatchGivesEveryChangeThePostMergeTestFromOneRun(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	batch := submitBatchTestedAtTip(r)
	// The tip merges last, after the changes it contains. Its merge is what
	// tells the gateway the tested commit is a landed batch tip.
	for _, b := range batch {
		if c := mergeBatchChange(r, b.id, b.head, b.merged); c.State != protocol.ChangeMerged {
			t.Fatalf("%s after merge is %s", b.id, c.State)
		}
	}
	for _, b := range batch {
		auto := afterMergeTestAt(r, b.id, b.merged)
		if auto == nil {
			t.Fatalf("%s has no after-merge test from the batch run", b.id)
		}
		if auto.Result != protocol.StepResultPass || auto.Fields[protocol.FieldSuite] != protocol.SuiteFull ||
			auto.Fields[protocol.FieldRun] != batchRun {
			t.Fatalf("%s recorded post-merge test: %+v", b.id, auto)
		}
		if !strings.Contains(auto.Note, "batch tip") {
			t.Errorf("%s note does not say where the result came from: %q", b.id, auto.Note)
		}
	}
}

// A change whose own after-merge test failed keeps that failure. Another change
// in the batch merging later must not write a pass over it.
func TestBatchKeepsAFailedAfterMergeTest(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	batch := submitBatchTestedAtTip(r)
	a, b, c := batch[0], batch[1], batch[2]
	mergeBatchChange(r, a.id, a.head, a.merged)
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: a.id,
		StepRef: protocol.StepRef{Step: protocol.StepTest, AfterMerge: true}, Result: protocol.StepResultFail, Commit: a.merged,
		Fields: map[string]string{protocol.FieldSuite: protocol.SuiteFull, protocol.FieldRun: batchRun}})
	mergeBatchChange(r, b.id, b.head, b.merged)
	mergeBatchChange(r, c.id, c.head, c.merged)

	var results []string
	for _, e := range afterMergeTestsAt(r, a.id, a.merged) {
		results = append(results, e.Result)
	}
	if len(results) != 1 || results[0] != protocol.StepResultFail {
		t.Fatalf("%s after-merge tests at %s = %v, want only the failure", a.id, a.merged, results)
	}
	if afterMergeTestAt(r, b.id, b.merged) == nil {
		t.Fatalf("%s got no post-merge test from the batch run, so the case did not run the batch path", b.id)
	}
}

// A current-revision full pass that did not test the batch tip is not
// credited, even when an older revision's full pass did test it. The older
// pass must not select the change for the batch's credit.
func TestBatchCreditsNoRevisionThatDidNotTestTheTip(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	batch := submitBatchTestedAtTip(r)
	a, b, c := batch[0], batch[1], batch[2]
	mergeBatchChange(r, c.id, c.head, c.merged)
	mergeBatchChange(r, b.id, b.head, b.merged)

	// Change a moves to a new head. Its revision 2 runs its own full suite on
	// that head, not on the batch tip.
	head2 := strings.Repeat("e", 40)
	r.submit(r.a, r.workerSubmit("agent-net/batch_1", head2))
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: a.id, StepRef: stepAccept, Result: protocol.StepResultPass, Commit: head2})
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: a.id, StepRef: protocol.StepRef{Step: protocol.StepTest}, Result: protocol.StepResultPass, Commit: head2,
		Fields: map[string]string{protocol.FieldSuite: protocol.SuiteFull, protocol.FieldRun: "https://ci.example/run/10"}})
	mergeBatchChange(r, a.id, head2, a.merged)

	if got := afterMergeTestAt(r, a.id, a.merged); got != nil {
		t.Fatalf("%s got a post-merge test from a run that never tested the batch tip: %+v", a.id, got)
	}
	if afterMergeTestAt(r, b.id, b.merged) == nil {
		t.Fatalf("%s got no post-merge test from the batch run, so the case did not run the batch path", b.id)
	}
}

const batchRun = "https://ci.example/run/9"

// batchTip is the commit the merge queue tested for the whole batch.
var batchTip = strings.Repeat("3", 40)

// batchChange is one change of a batch: its id, its head and the commit it
// merges at.
type batchChange struct {
	id, head, merged string
}

// submitBatchTestedAtTip submits three changes whose full suite ran on the
// batch tip, and gives each its accept and test. Only the change at the tip
// merges at the tip. The caller merges the rest.
func submitBatchTestedAtTip(r *deliveryRig) []batchChange {
	r.t.Helper()
	merged := map[string]string{commitA: strings.Repeat("1", 40), commitB: strings.Repeat("2", 40), commitC: batchTip}
	var batch []batchChange
	for i, head := range []string{commitA, commitB, commitC} {
		q := r.workerSubmit("agent-net/batch_"+string(rune('1'+i)), head)
		id := r.submit(r.a, q).Change.Change.ID
		batch = append(batch, batchChange{id: id, head: head, merged: merged[head]})
	}
	for _, b := range batch {
		r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: b.id, StepRef: stepAccept, Result: protocol.StepResultPass, Commit: b.head})
		r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: b.id, StepRef: protocol.StepRef{Step: protocol.StepReview}, Result: protocol.StepResultPass, Commit: b.head})
		r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: b.id, StepRef: protocol.StepRef{Step: protocol.StepTest}, Result: protocol.StepResultPass, Commit: b.head,
			Fields: map[string]string{protocol.FieldSuite: protocol.SuiteFull, protocol.FieldRun: batchRun, protocol.FieldTestedCommit: batchTip}})
	}
	return batch
}

// mergeBatchChange reports the merge of change id from head into merged.
func mergeBatchChange(r *deliveryRig, id, head, merged string) protocol.Change {
	r.t.Helper()
	yes := true
	return r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: id, StepRef: protocol.StepRef{Step: protocol.StepMerge}, Result: protocol.StepResultPass,
		Commit: head, Fields: map[string]string{protocol.FieldMergedCommit: merged}, MergeContainsHead: &yes}).Change.Change
}

// afterMergeTestsAt lists the after-merge test evidence of change id on commit.
func afterMergeTestsAt(r *deliveryRig, id, commit string) []protocol.Evidence {
	r.t.Helper()
	var out []protocol.Evidence
	for _, e := range r.get(id).Evidence {
		if e.Step == protocol.StepTest && e.AfterMerge && e.Commit == commit {
			out = append(out, e)
		}
	}
	return out
}

// afterMergeTestAt returns the passing after-merge test of change id on commit,
// or nil. It is the test the batch path writes.
func afterMergeTestAt(r *deliveryRig, id, commit string) *protocol.Evidence {
	r.t.Helper()
	for _, e := range afterMergeTestsAt(r, id, commit) {
		if e.Result == protocol.StepResultPass {
			return &e
		}
	}
	return nil
}
