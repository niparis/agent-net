package gateway

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// wakeOfflineStepOwners reads a task's holders while the task rows are open. On
// a read pool of one connection a nested read waits for the connection the open
// rows hold, so the rows must be read and closed first.
func TestWakeOfflineStepOwnersClosesRowsBeforeReadingHolds(t *testing.T) {
	old := readPoolMax
	readPoolMax = 1
	defer func() { readPoolMax = old }()

	r := newCallerAgentRig(t)
	if pool := r.s.db.Readers(); pool == nil || pool.Stats().MaxOpenConnections != 1 {
		t.Fatalf("test needs a read pool of one connection, got %v", pool)
	}
	if _, err := r.s.WriteSettings([]SettingsChange{{Key: "charter.autonomy_mode", Level: "repo", Scope: "demo",
		Value: json.RawMessage(`"wake"`)}}, "owner", "test"); err != nil {
		t.Fatal(err)
	}
	caller := r.onlyOfflineSession("codex")
	q := r.workerSubmit("feature/wake-pool", commitA)
	q.SessionID = caller
	if _, err := r.s.SubmitChange(r.a, q); err != nil {
		t.Fatal(err)
	}
	snap, err := callerLeadsJSON(r.s.db)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		r.g.wakeOfflineStepOwners(context.Background(), snap)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("wakeOfflineStepOwners waited for the connection its own rows held")
	}
	if id := r.waitWake(); id != caller {
		t.Fatalf("woke %s, want %s", id, caller)
	}
}
