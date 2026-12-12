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
		auto.Fields[protocol.FieldRun] != "https://ci.example/run/42" || auto.Fields[protocol.FieldIndependent] == "" {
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
	tip := strings.Repeat("3", 40)
	merged := map[string]string{commitA: strings.Repeat("1", 40), commitB: strings.Repeat("2", 40), commitC: tip}
	run := "https://ci.example/run/9"
	yes := true
	stepTest := protocol.StepRef{Step: protocol.StepTest}
	stepMerge := protocol.StepRef{Step: protocol.StepMerge}

	type batchChange struct {
		id     string
		head   string
		merged string
	}
	var order []batchChange
	for i, head := range []string{commitA, commitB, commitC} {
		q := r.workerSubmit("agent-net/batch_"+string(rune('1'+i)), head)
		id := r.submit(r.a, q).Change.Change.ID
		order = append(order, batchChange{id: id, head: head, merged: merged[head]})
	}
	for _, b := range order {
		r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: b.id, StepRef: stepAccept, Result: protocol.StepResultPass, Commit: b.head})
		r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: b.id, StepRef: stepTest, Result: protocol.StepResultPass, Commit: b.head,
			Fields: map[string]string{protocol.FieldSuite: protocol.SuiteFull, protocol.FieldRun: run, protocol.FieldTestedCommit: tip}})
	}
	// The tip merges last, after the changes it contains. Its merge is what
	// tells the gateway the tested commit is a landed batch tip.
	for _, b := range order {
		c := r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: b.id, StepRef: stepMerge, Result: protocol.StepResultPass,
			Commit: b.head, Fields: map[string]string{protocol.FieldMergedCommit: b.merged}, MergeContainsHead: &yes}).Change.Change
		if c.State != protocol.ChangeMerged {
			t.Fatalf("%s after merge is %s", b.id, c.State)
		}
	}
	for _, b := range order {
		var auto *protocol.Evidence
		evidence := r.get(b.id).Evidence
		for i := range evidence {
			e := evidence[i]
			if e.Step == protocol.StepTest && e.AfterMerge && e.Commit == b.merged {
				auto = &evidence[i]
			}
		}
		if auto == nil {
			t.Fatalf("%s has no after-merge test from the batch run", b.id)
		}
		if auto.Result != protocol.StepResultPass || auto.Fields[protocol.FieldSuite] != protocol.SuiteFull ||
			auto.Fields[protocol.FieldRun] != run || auto.Fields[protocol.FieldIndependent] == "" {
			t.Fatalf("%s recorded post-merge test: %+v", b.id, auto)
		}
		if !strings.Contains(auto.Note, "batch tip") {
			t.Errorf("%s note does not say where the result came from: %q", b.id, auto.Note)
		}
	}
}
