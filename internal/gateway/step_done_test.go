package gateway

import (
	"context"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A step that is done leaves no task and no notice behind: its evidence is the
// record. Before the step tables rework the task stayed with a done flag and
// its notices stayed in a table for ever. A notice that another open task of
// the same message still points at stays until that task ends too.
func TestDoneStepLeavesNoTaskOrNoticeBehind(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	callerNeedsSharedPipeline(t, r)
	id := r.submit(r.a, r.workerSubmit("feature/done", commitA)).Change.Change.ID
	r.g.dispatchStepTasks(context.Background())
	var notice, state string
	if err := r.s.db.QueryRow(`SELECT n.message_id,m.state FROM `+stepNoticesSQL+` n JOIN messages m ON m.id=n.message_id WHERE n.change_id=? AND n.step='accept'`, id).Scan(&notice, &state); err != nil || state != "stored" {
		t.Fatalf("accept notice before the report = %q %q, %v; want one stored notice", notice, state, err)
	}
	count := func(name, query string, want int) {
		t.Helper()
		var n int
		if err := r.s.db.QueryRow(query, id).Scan(&n); err != nil || n != want {
			t.Errorf("%s = %d, %v; want %d", name, n, err, want)
		}
	}
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: id, StepRef: protocol.StepRef{Step: protocol.StepAccept}, Result: protocol.StepResultPass, Commit: commitA})
	count("tasks of the accepted step", `SELECT count(*) FROM delivery_step_tasks WHERE change_id=? AND step='accept'`, 0)
	count("notices of the accepted step", `SELECT count(*) FROM `+stepNoticesSQL+` WHERE change_id=? AND step='accept'`, 0)
	count("evidence of the accepted step", `SELECT count(*) FROM delivery_evidence WHERE change_id=? AND step='accept' AND result='pass'`, 1)
	// The notice named the next step too, so the task of that step still holds it.
	count("notice held by the next step", `SELECT count(*) FROM `+stepNoticesSQL+` WHERE change_id=? AND message_id='`+notice+`'`, 1)

	// Closing the change ends the last tasks, and the notice expires with them.
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: id, StepRef: protocol.StepRef{Step: protocol.StepMerge}, Result: protocol.StepResultClose, Commit: commitA, Note: "not needed"})
	count("tasks after the close", `SELECT count(*) FROM delivery_step_tasks WHERE change_id=?`, 0)
	count("undelivered copies of the notice", `SELECT count(*) FROM messages WHERE id='`+notice+`' AND state IN ('stored','dispatched')`, 0)
}
