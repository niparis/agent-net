package daemon

import (
	"strings"
	"testing"
	"time"
)

func walFrameCount(t *testing.T, st *state) int {
	t.Helper()
	var busy, frames, folded int
	if err := st.db.QueryRow(`PRAGMA wal_checkpoint(NOOP)`).Scan(&busy, &frames, &folded); err != nil {
		t.Fatalf("wal_checkpoint(NOOP): %v", err)
	}
	return frames
}

func truncateWAL(t *testing.T, st *state) {
	t.Helper()
	if _, err := st.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatalf("wal_checkpoint(TRUNCATE): %v", err)
	}
}

func TestOpenStateUsesSynchronousNormal(t *testing.T) {
	st, err := openState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()

	var syncMode int
	if err := st.db.QueryRow(`PRAGMA synchronous`).Scan(&syncMode); err != nil {
		t.Fatal(err)
	}
	// 0=OFF, 1=NORMAL, 2=FULL. Match internal/db/db.go so commits in WAL mode
	// do not fsync on every write.
	if syncMode != 1 {
		t.Fatalf("daemon.db PRAGMA synchronous = %d, want 1 (NORMAL)", syncMode)
	}
}

func TestUnchangedSettingsSnapshotDoesNotWriteWAL(t *testing.T) {
	st, err := openState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()

	d := &Daemon{st: st}
	raw := []byte(`{"revision":42,"recipe":"r1","values":[]}`)
	store, err := d.useSettingsSnapshot(raw, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := store(); err != nil {
		t.Fatal(err)
	}

	var firstReceivedAt int64
	if err := st.db.QueryRow(`SELECT received_at FROM settings_snapshot WHERE id=1`).Scan(&firstReceivedAt); err != nil {
		t.Fatal(err)
	}
	truncateWAL(t, st)

	// Re-accept the identical snapshot (both first=false and first=true on reconnect).
	for _, first := range []bool{false, true} {
		store, err := d.useSettingsSnapshot(raw, first)
		if err != nil {
			t.Fatal(err)
		}
		if err := store(); err != nil {
			t.Fatal(err)
		}
	}
	if frames := walFrameCount(t, st); frames != 0 {
		t.Fatalf("unchanged settings.sync wrote %d WAL frames, want 0", frames)
	}
	var afterReceivedAt int64
	if err := st.db.QueryRow(`SELECT received_at FROM settings_snapshot WHERE id=1`).Scan(&afterReceivedAt); err != nil {
		t.Fatal(err)
	}
	if afterReceivedAt != firstReceivedAt {
		t.Fatalf("received_at changed from %d to %d on unchanged snapshot", firstReceivedAt, afterReceivedAt)
	}

	// Reload into a fresh Daemon instance and verify reconnect sync is also a no-op.
	d2 := &Daemon{st: st}
	if err := d2.loadSettingsSnapshot(); err != nil {
		t.Fatal(err)
	}
	truncateWAL(t, st)
	store, err = d2.useSettingsSnapshot(raw, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := store(); err != nil {
		t.Fatal(err)
	}
	if frames := walFrameCount(t, st); frames != 0 {
		t.Fatalf("reloaded unchanged settings.sync wrote %d WAL frames, want 0", frames)
	}

	// A changed revision must still write.
	newer := []byte(`{"revision":43,"recipe":"r1","values":[]}`)
	store, err = d2.useSettingsSnapshot(newer, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := store(); err != nil {
		t.Fatal(err)
	}
	var rev int64
	if err := st.db.QueryRow(`SELECT revision FROM settings_snapshot WHERE id=1`).Scan(&rev); err != nil {
		t.Fatal(err)
	}
	if rev != 43 {
		t.Fatalf("revision = %d, want 43", rev)
	}
}

func TestKeepWorkerActiveTouchesOnlyLastActive(t *testing.T) {
	st, err := openState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()

	d := &Daemon{st: st}
	base := time.Now().Add(-time.Minute).Truncate(time.Nanosecond)
	bigTask := strings.Repeat("x", 64*1024)
	row := workerRow{
		ID: "w_active", Harness: "claude", Project: "proj", Path: "/tmp/p", Owner: "s1",
		SessionID: "s_active", NativeID: "n_active", PID: 1234, PGID: 1234,
		StartToken: "tok", StartedAt: base, LastActive: base,
		TaskFull: bigTask, TaskText: "task", Title: "title", Permissions: "standard",
		AutoContinue: true,
	}
	if err := st.saveWorker(row); err != nil {
		t.Fatal(err)
	}
	// Seed a sentinel cleanup_worktrees row to verify keepWorkerActive does not touch it.
	if _, err := st.db.Exec(`INSERT INTO cleanup_worktrees(worker_id,project,path,branch,ended_at,harness) VALUES(?,?,?,?,?,?)`,
		row.ID, "/tmp/p", "/tmp/wt", "br", base.UnixNano(), "claude"); err != nil {
		t.Fatal(err)
	}

	w := &worker{
		id: row.ID, harness: row.Harness, project: row.Project, path: row.Path, owner: row.Owner,
		sessionID: row.SessionID, nativeID: row.NativeID, pid: row.PID, pgid: row.PGID,
		token: row.StartToken, startedAt: row.StartedAt, lastActive: row.LastActive,
		savedAt: base, taskFull: bigTask, taskText: "task", title: "title",
		permissions: row.Permissions, autoContinue: row.AutoContinue,
	}

	// Same/older timestamp writes nothing.
	truncateWAL(t, st)
	w.savedAt = base.Add(-time.Minute)
	d.keepWorkerActive(w, base)
	if frames := walFrameCount(t, st); frames != 0 {
		t.Fatalf("keepWorkerActive with unchanged timestamp wrote %d WAL frames, want 0", frames)
	}

	// Newer timestamp via keepWorkerActive updates last_active only, leaves
	// task_full intact, and does not touch cleanup_worktrees.
	next := base.Add(20 * time.Second)
	w.savedAt = base
	d.keepWorkerActive(w, next)
	var cleanupCount int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM cleanup_worktrees WHERE worker_id=?`, row.ID).Scan(&cleanupCount); err != nil {
		t.Fatal(err)
	}
	if cleanupCount != 1 {
		t.Fatalf("keepWorkerActive deleted cleanup_worktrees row (count=%d, want 1); expected touch-only update", cleanupCount)
	}
	var gotActive int64
	var gotTaskLen int
	if err := st.db.QueryRow(`SELECT last_active, LENGTH(task_full) FROM workers WHERE id=?`, row.ID).Scan(&gotActive, &gotTaskLen); err != nil {
		t.Fatal(err)
	}
	if gotActive != next.UnixNano() {
		t.Fatalf("last_active = %d, want %d", gotActive, next.UnixNano())
	}
	if gotTaskLen != len(bigTask) {
		t.Fatalf("task_full length = %d, want %d", gotTaskLen, len(bigTask))
	}
	if frames := walFrameCount(t, st); frames != 1 {
		t.Fatalf("keepWorkerActive wrote %d WAL frames, want 1", frames)
	}

	// Ended worker is never touched.
	row.EndedReason = "handback"
	if err := st.saveWorker(row); err != nil {
		t.Fatal(err)
	}
	truncateWAL(t, st)
	later := next.Add(time.Minute)
	w.savedAt = base
	d.keepWorkerActive(w, later)
	if frames := walFrameCount(t, st); frames != 0 {
		t.Fatalf("keepWorkerActive on ended worker wrote %d WAL frames, want 0", frames)
	}
	var endedActive int64
	if err := st.db.QueryRow(`SELECT last_active FROM workers WHERE id=?`, row.ID).Scan(&endedActive); err != nil {
		t.Fatal(err)
	}
	if endedActive != base.UnixNano() {
		t.Fatalf("ended worker last_active changed to %d, want %d", endedActive, base.UnixNano())
	}
}
