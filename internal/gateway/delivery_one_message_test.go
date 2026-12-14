package gateway

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// reviewByNode gives review to another node. A caller whose pipeline has only
// its own steps is not sent them until they have waited.
func (r *deliveryRig) reviewByNode() {
	r.t.Helper()
	if err := r.s.AddArchitect("reviewer", "owner"); err != nil {
		r.t.Fatal(err)
	}
	if err := r.s.SetDeliveryOwner(protocol.DeliveryOwnerSetRequest{Project: "demo", Step: "review", Node: "reviewer"}, "owner"); err != nil {
		r.t.Fatal(err)
	}
}

// handback submits a worker's hand-back whose done notice is still to come.
func (r *deliveryRig) handback(branch string) protocol.Change {
	r.t.Helper()
	q := r.workerSubmit(branch, commitA)
	q.WithWorkerNotice = true
	return r.submit(r.a, q).Change.Change
}

// doneNotice sends the hand-back notice of c, as the worker's daemon does.
func (r *deliveryRig) doneNotice(c protocol.Change) {
	r.t.Helper()
	body := protocol.FormatWorkerNotice(protocol.WorkerNotice{Status: "done", Session: r.worker, Harness: "claude", Project: "demo", Host: "fixture", Worktree: "/tmp/fixture/worktree", Branch: c.Branch, Head: c.HeadCommit, Change: c.ID}, "Done.\ncomplete: yes")
	if _, err := deliveryCall[protocol.MessageSent](r, r.a, "msg.send", protocol.MsgSend{Sender: r.worker, Recipient: r.caller, Type: protocol.TypeNotification, Body: body, WorkerNotice: true}); err != nil {
		r.t.Fatal(err)
	}
}

// inbox lists the bodies still to be delivered to a session, oldest first. A
// message folded into another one is not listed.
func (r *deliveryRig) inbox(session string) []string {
	r.t.Helper()
	rows, err := r.s.db.Query(`SELECT body FROM messages WHERE recipient=? AND batch_id='' AND state IN ('stored','dispatched') ORDER BY rowid`, session)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, body)
	}
	if err := rows.Err(); err != nil {
		r.t.Fatal(err)
	}
	return out
}

// A hand-back's step task waits for its done notice, also when the caller has
// a reminder due in the same pass and a later pass or the quiet-window timer
// comes before the notice. The caller then gets one message.
func TestHandbackStepTaskWaitsForTheDoneNotice(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	r.reviewByNode()
	r.g.stepTaskQuietWindow = time.Hour // the test fires the timer itself
	defer r.g.flushStepTaskBatches()
	older := r.submit(r.a, r.workerSubmit("feature/older", commitA)).Change.Change
	r.g.dispatchStepTasks(context.Background())
	r.clk.advance(3 * time.Hour) // the older step is due for a reminder
	before := len(r.inbox(r.caller))

	c := r.handback("feature/handback")
	r.g.dispatchStepTasks(context.Background())
	gen, _ := r.g.pendingStepBatch(r.caller)
	r.g.flushStepTasksArmed(r.caller, gen)
	if got := r.inbox(r.caller)[before:]; len(got) != 0 {
		t.Fatalf("sent before the done notice: %q", got)
	}
	r.doneNotice(c)
	r.g.dispatchStepTasks(context.Background())
	got := r.inbox(r.caller)[before:]
	if len(got) != 1 || !strings.HasPrefix(got[0], "[agent-net worker notice]\n") || !strings.Contains(got[0], c.ID) ||
		!strings.Contains(got[0], "step:") || strings.Contains(got[0], older.ID) {
		t.Fatalf("want one done notice with the steps of %s, got %q", c.ID, got)
	}
}

// A done notice takes only its own change's steps out of the caller's batch.
func TestHandbackFlushesOnlyItsOwnChange(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	r.reviewByNode()
	r.g.stepTaskQuietWindow = time.Hour
	defer r.g.flushStepTaskBatches()
	r.submit(r.a, r.workerSubmit("feature/first", commitA)) // sent at once
	r.g.dispatchStepTasks(context.Background())
	other := r.submit(r.a, r.workerSubmit("feature/other", commitA)).Change.Change
	c := r.handback("feature/handback")
	r.g.dispatchStepTasks(context.Background())
	before := len(r.inbox(r.caller))

	r.doneNotice(c)
	r.g.dispatchStepTasks(context.Background())
	got := r.inbox(r.caller)[before:]
	if len(got) != 1 || !strings.Contains(got[0], c.ID) || strings.Contains(got[0], other.ID) {
		t.Fatalf("want one done notice for %s alone, got %q", c.ID, got)
	}
	r.g.flushStepTaskBatches()
	if got := r.inbox(r.caller)[before+1:]; len(got) != 1 || !strings.Contains(got[0], other.ID) {
		t.Fatalf("the batched step of %s: %q", other.ID, got)
	}
}

// A session that submits its own change reads the next steps in the reply, so
// no step task wakes it for them. Another owner still gets its task, and the
// submitter is still reminded later.
func TestSelfSubmitSendsTheSubmitterNoStepTask(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	r.reviewByNode()
	reviewer, err := r.s.UpsertSession(r.b, protocol.SessionInfo{Harness: "claude", NativeID: "rev", Repo: protocol.RepoInfo{Project: "reviewer"}})
	if err != nil {
		t.Fatal(err)
	}
	q := r.workerSubmit("feature/self", commitA)
	q.Origin = protocol.ChangeOrigin{Kind: protocol.OriginSession, SessionID: r.caller}
	q.Risk = 5 // review is ready together with accept

	c := r.submit(r.a, q).Change.Change
	r.g.dispatchStepTasks(context.Background())
	if got := r.inbox(r.caller); len(got) != 0 {
		t.Fatalf("the submitter was sent: %q", got)
	}
	if got := r.inbox(reviewer); len(got) != 1 || !strings.Contains(got[0], c.ID) {
		t.Fatalf("the other owner's task: %q", got)
	}
	r.clk.advance(3 * time.Hour)
	r.g.dispatchStepTasks(context.Background())
	var reminded bool
	for _, body := range r.inbox(r.caller) {
		reminded = reminded || (strings.HasPrefix(body, "[agent-net step task reminder") && strings.Contains(body, c.ID))
	}
	if !reminded {
		t.Fatalf("no reminder for the submitter: %q", r.inbox(r.caller))
	}
}

// A stuck step task that cannot be read ends the pass with the error.
func TestStuckStepScanErrorIsReported(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	var logged bytes.Buffer
	c := r.submit(r.a, r.workerSubmit("feature/stuck", commitA)).Change.Change
	r.g.logger = log.New(&logged, "", 0)
	if _, err := r.s.db.Exec(`UPDATE delivery_step_tasks SET created_at=0.5 WHERE change_id=?`, c.ID); err != nil {
		t.Fatal(err)
	}
	r.g.checkStuckStepTasks(context.Background(), time.Minute)
	if !strings.Contains(logged.String(), "stuck step tasks scan") {
		t.Fatalf("the scan error was not reported: %q", logged.String())
	}
}
