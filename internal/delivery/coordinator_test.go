package delivery

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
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

func TestTopSessionIsEmptyWithoutAHook(t *testing.T) {
	t.Parallel()
	store, _ := newTestStore(t, StoreDeps{})
	top, err := store.topSession()
	if err != nil || top != "" {
		t.Fatalf("topSession with no hook = %q, %v; want an empty session", top, err)
	}
}
