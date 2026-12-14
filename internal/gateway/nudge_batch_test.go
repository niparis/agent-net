package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func nudgeMessages(t *testing.T, r *deliveryRig) []protocol.Message {
	t.Helper()
	ms, err := r.s.Pending(r.a, true)
	if err != nil {
		t.Fatal(err)
	}
	var out []protocol.Message
	for _, m := range ms {
		if m.From == "agent-net" && m.To == r.caller {
			out = append(out, m)
		}
	}
	return out
}

func TestStepRemindersPullForwardOneHour(t *testing.T) {
	t.Parallel()
	r := setupMergerRig(t)
	first := r.submit(r.a, r.workerSubmit("feature/first", commitA)).Change.Change.ID
	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTasks(r.caller)
	r.clk.advance(20 * time.Minute)
	second := r.submit(r.a, r.workerSubmit("feature/second", commitA)).Change.Change.ID
	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTasks(r.caller)
	if _, err := r.s.db.Exec(`UPDATE messages SET state='delivered' WHERE recipient=?`, r.caller); err != nil {
		t.Fatal(err)
	}
	r.clk.advance(60 * time.Minute)
	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTasks(r.caller)
	if got := nudgeMessages(t, r); len(got) != 0 {
		t.Fatalf("future candidates alone triggered a nudge: %+v", got)
	}
	r.clk.advance(41 * time.Minute)
	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTasks(r.caller)
	got := nudgeMessages(t, r)
	if len(got) != 1 || !strings.Contains(got[0].Body, first) || !strings.Contains(got[0].Body, second) {
		t.Fatalf("want one message with both reminders: %+v", got)
	}
	if _, err := r.s.db.Exec(`UPDATE messages SET state='delivered' WHERE recipient=?`, r.caller); err != nil {
		t.Fatal(err)
	}
	r.clk.advance(20 * time.Minute)
	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTasks(r.caller)
	if got := nudgeMessages(t, r); len(got) != 0 {
		t.Fatalf("pulled-forward reminder repeated: %+v", got)
	}
}

func TestStuckAndStepReminderShareMessage(t *testing.T) {
	t.Parallel()
	r := setupMergerRig(t)
	first := r.submit(r.a, r.workerSubmit("feature/remind", commitA)).Change.Change.ID
	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTasks(r.caller)
	second := r.submit(r.a, r.workerSubmit("feature/stuck", commitA)).Change.Change.ID
	if _, err := r.s.db.Exec(`UPDATE delivery_step_tasks SET owner_node='absent',created_at=? WHERE change_id=?`, r.clk.t.Add(-10*time.Hour).Unix(), second); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.Exec(`UPDATE messages SET state='delivered' WHERE recipient=?`, r.caller); err != nil {
		t.Fatal(err)
	}
	r.clk.advance(2*time.Hour + time.Minute)
	r.g.dispatchStepTasks(context.Background())
	r.g.flushStepTasks(r.caller)
	got := nudgeMessages(t, r)
	if len(got) != 1 || !strings.Contains(got[0].Body, first) || !strings.Contains(got[0].Body, second) || !strings.Contains(got[0].Body, "nobody claimed it") {
		t.Fatalf("want reminder and stuck notice in one message: %+v", got)
	}
}
