package gateway

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// wakeOfflineStepOwners reads a task's notices and holders while the task rows
// are open. On a read pool of one connection a nested read waits for the
// connection the open rows hold, so the rows must be read and closed first.
func TestWakeOfflineStepOwnersClosesRowsBeforeReadingHolds(t *testing.T) {
	old := readPoolMax
	readPoolMax = 1
	defer func() { readPoolMax = old }()

	submit := func(t *testing.T, r *callerAgentRig, caller, branch string) {
		t.Helper()
		q := r.workerSubmit(branch, commitA)
		q.SessionID = caller
		if _, err := r.s.SubmitChange(r.a, q); err != nil {
			t.Fatal(err)
		}
	}

	wakeAndWait := func(t *testing.T, r *callerAgentRig, cutoff int64) {
		t.Helper()
		snap, err := callerLeadsJSON(r.s.db)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			r.g.wakeOfflineStepOwners(context.Background(), cutoff, snap)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("wakeOfflineStepOwners waited for the connection its own rows held")
		}
	}

	t.Run("held task wakes nobody", func(t *testing.T) {
		r := newCallerAgentRig(t)
		if pool := r.s.db.r.Load(); pool == nil || pool.Stats().MaxOpenConnections != 1 {
			t.Fatalf("test needs a read pool of one connection, got %v", pool)
		}
		caller := r.onlyOfflineSession("codex")
		submit(t, r, caller, "feature/wake-pool-held")
		wakeAndWait(t, r, 0)
		select {
		case id := <-r.wakes:
			t.Fatalf("held task woke %s", id)
		default:
		}
	})

	// The same caller-only task, old enough for a reminder, is not held: the
	// one-connection pool still wakes the same session.
	t.Run("reminded task wakes the caller", func(t *testing.T) {
		r := newCallerAgentRig(t)
		if _, err := r.s.WriteSettings([]SettingsChange{{Key: "charter.autonomy_mode", Level: "repo", Scope: "demo",
			Value: json.RawMessage(`"wake"`)}}, "owner", "test"); err != nil {
			t.Fatal(err)
		}
		caller := r.onlyOfflineSession("codex")
		submit(t, r, caller, "feature/wake-pool-reminded")
		r.clk.advance(3 * time.Hour)
		wakeAndWait(t, r, r.s.now().Add(-2*time.Hour).UnixNano())
		if id := r.waitWake(); id != caller {
			t.Fatalf("woke %s, want %s", id, caller)
		}
	})
}
