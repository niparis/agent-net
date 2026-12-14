package delivery

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"

	_ "modernc.org/sqlite"
)

// newTestStore opens a SQLite file in a temp dir, so a test never touches the
// real gateway database.
func newTestStore(t *testing.T, deps StoreDeps) (*Store, *sql.DB) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "delivery.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return NewStore(db, deps), db
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func TestPendingBatchStaleTimerDoesNotCutTheBurst(t *testing.T) {
	t.Parallel()
	store, _ := newTestStore(t, StoreDeps{})
	flushed := 0
	c := NewCoordinator(store, CoordDeps{OnBatchFlushed: func(string) { flushed++ }})
	c.stepBatches["s1"] = &stepTaskBatch{session: "s1", targets: []TaskTarget{{id: "ch", ref: protocol.StepRef{Step: "accept"}}}, timerGen: 2}

	gen, waiting := c.PendingBatch("s1")
	if gen != 2 || waiting != 1 {
		t.Fatalf("pending batch = gen %d with %d tasks, want gen 2 with 1", gen, waiting)
	}
	c.FlushStepTasksArmed("s1", 1)
	if flushed != 0 {
		t.Fatalf("a stale timer flushed the batch: %d flushes", flushed)
	}
	if gen, waiting := c.PendingBatch("s1"); gen != 2 || waiting != 1 {
		t.Fatalf("a stale timer changed the batch: gen %d with %d tasks", gen, waiting)
	}
	c.FlushStepTasksArmed("s1", 2)
	if flushed != 1 {
		t.Fatalf("the armed timer flushed %d times, want once", flushed)
	}
	if _, waiting := c.PendingBatch("s1"); waiting != 0 {
		t.Fatalf("the flushed batch kept %d tasks", waiting)
	}
}

func TestCoordinatorCloseStopsTimersAndClearsBatches(t *testing.T) {
	t.Parallel()
	store, _ := newTestStore(t, StoreDeps{})
	c := NewCoordinator(store, CoordDeps{})
	timer := time.AfterFunc(time.Hour, func() {})
	c.stepBatches["s1"] = &stepTaskBatch{session: "s1", targets: []TaskTarget{{id: "ch"}}, timer: timer, timerGen: 1}

	c.Close()
	if timer.Stop() {
		t.Fatal("Close left a pending quiet-window timer running")
	}
	if gen, waiting := c.PendingBatch("s1"); gen != 0 || waiting != 0 {
		t.Fatalf("Close kept the batch: gen %d with %d tasks", gen, waiting)
	}
}

func TestWaitingLogLinesOncePerTextChange(t *testing.T) {
	t.Parallel()
	var log waitingLog
	if !log.line("demo", "demo: 1 change") {
		t.Fatal("the first text was not logged")
	}
	if log.line("demo", "demo: 1 change") {
		t.Fatal("unchanged text was logged twice")
	}
	if !log.line("demo", "demo: 2 changes") {
		t.Fatal("changed text was not logged")
	}
	log.keep(map[string]bool{})
	if !log.line("demo", "demo: 2 changes") {
		t.Fatal("a cleared project did not log its text again")
	}
}

func TestHandleFrameAndTestRunRefuseWhatTheyCannotRead(t *testing.T) {
	t.Parallel()
	store, _ := newTestStore(t, StoreDeps{})
	c := NewCoordinator(store, CoordDeps{})
	ctx := context.Background()

	if _, ok, err := c.HandleFrame(ctx, "n1", "node.unknown", nil, nil); ok || err != nil {
		t.Fatalf("unknown frame = ok %v, err %v; want not handled", ok, err)
	}
	_, ok, err := c.HandleFrame(ctx, "n1", protocol.FrameChangeGet, []byte("{"), nil)
	var rejection Rejection
	if !ok || !errors.As(err, &rejection) {
		t.Fatalf("malformed change.get = ok %v, err %v; want a Rejection", ok, err)
	}
	if _, ok, err := c.HandleTestRun("n1", "node.unknown", nil); ok || err != nil {
		t.Fatalf("unknown test run = ok %v, err %v; want not handled", ok, err)
	}
	if _, ok, err := c.HandleTestRun("n1", protocol.FrameNodeTestRun, []byte("{")); !ok || !errors.As(err, &rejection) {
		t.Fatalf("malformed test run = ok %v, err %v; want a Rejection", ok, err)
	}

	answer := []byte(`{"owner":"o1","session":"s1","words_verified":false,"request":{"change":"ch_1","step_ref":{"step":"accept"},"result":"pass","commit":"0000000000000000000000000000000000000000"}}`)
	if _, ok, err := c.HandleFrame(ctx, "n1", protocol.FrameDeliveryOwnerAnswer, answer, func(string) bool { return false }); !ok || !errors.As(err, &rejection) {
		t.Fatalf("an owner answer from another node = ok %v, err %v; want a Rejection", ok, err)
	}
	if _, ok, err := c.HandleFrame(ctx, "n1", protocol.FrameDeliveryOwnerAnswer, answer, func(string) bool { return true }); !ok || !errors.As(err, &rejection) {
		t.Fatalf("an owner answer without the owner's words = ok %v, err %v; want a Rejection", ok, err)
	}
}

func TestDueStuckSessionsNamesCallerAndTopOnly(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	store, db := newTestStore(t, StoreDeps{
		Now:        func() time.Time { return now },
		TopSession: func() (string, error) { return "s-top", nil },
	})
	for _, stmt := range []string{
		`CREATE TABLE delivery_changes (id TEXT NOT NULL, revision INTEGER NOT NULL DEFAULT 0, state TEXT NOT NULL DEFAULT '', caller TEXT NOT NULL DEFAULT '', title TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE delivery_step_tasks (change_id TEXT NOT NULL, revision INTEGER NOT NULL DEFAULT 0, step TEXT NOT NULL, for_step TEXT NOT NULL DEFAULT '', after_merge INTEGER NOT NULL DEFAULT 0, owner_node TEXT NOT NULL DEFAULT '', claimed_by TEXT NOT NULL DEFAULT '', waiting_at INTEGER NOT NULL DEFAULT 0, waiting_until INTEGER NOT NULL DEFAULT 0, stuck_notified INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE delivery_evidence (change_id TEXT NOT NULL, at INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE sessions (id TEXT NOT NULL)`,
		`CREATE TABLE messages (sender TEXT NOT NULL DEFAULT '', idem_key TEXT NOT NULL DEFAULT '')`,
	} {
		mustExec(t, db, stmt)
	}
	mustExec(t, db, `INSERT INTO sessions(id) VALUES('s-caller'),('s-merger'),('s-wait'),('s-notified')`)
	mustExec(t, db, `INSERT INTO delivery_changes(id,revision,state,caller) VALUES
		('ch-caller',1,'open','s-caller'),('ch-top',1,'open','s-merger'),
		('ch-wait',1,'open','s-wait'),('ch-notified',1,'open','s-notified')`)
	old := now.Add(-2 * time.Hour).Unix()
	mustExec(t, db, `INSERT INTO delivery_step_tasks(change_id,revision,step,for_step,after_merge,owner_node,claimed_by,created_at) VALUES
		('ch-caller',1,'accept','',0,'/caller','',?),
		('ch-top',1,'accept','',0,'/caller','',?),
		('ch-wait',1,'accept','',0,'/caller','',?),
		('ch-notified',1,'accept','',0,'/caller','',?)`, old, old, old, old)
	// The waiting task is paused now, so it is not stuck.
	mustExec(t, db, `UPDATE delivery_step_tasks SET waiting_at=? WHERE change_id='ch-wait'`, now.Unix())
	// The notified task already has its notice, keyed by the same rule.
	mustExec(t, db, `INSERT INTO messages(sender,idem_key) VALUES('agent-net','delivery:stuck:ch-notified:1:accept::0')`)

	// The merger's caller step belongs to the merger's parent; here that
	// parent is empty, so the notice goes to the top session.
	due, err := store.DueStuckSessions(time.Hour, `{"s-merger":""}`)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"s-caller": true, "s-top": true}
	if !reflect.DeepEqual(due, want) {
		t.Fatalf("due stuck sessions = %v, want %v", due, want)
	}
}

func TestTopSessionIsEmptyWithoutAHook(t *testing.T) {
	t.Parallel()
	store, _ := newTestStore(t, StoreDeps{})
	top, err := store.topSession()
	if err != nil || top != "" {
		t.Fatalf("topSession with no hook = %q, %v; want an empty session", top, err)
	}
}
