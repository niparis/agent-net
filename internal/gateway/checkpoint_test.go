package gateway

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/sqlitecache"
)

// openSlowSyncStore opens a store whose fsyncs run hook first.
func openSlowSyncStore(t testing.TB, hook func(), logf func(event string, kv ...any), with ...func(*storeOpen)) *Store {
	t.Helper()
	// SQLite opens the resolved path, and the hook matches on it.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	armed := false
	onSync(t, dir, func(string) {
		mu.Lock()
		run := armed
		mu.Unlock()
		if run {
			hook()
		}
	})
	o := storeOpen{seed: seedFromTemplate, vfs: slowSyncVFS, logf: logf}
	for _, set := range with {
		set(&o)
	}
	s, err := openStoreWith(filepath.Join(dir, "gateway.db"), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if _, err := s.db.Exec(`CREATE TABLE ckpt_test (b BLOB)`); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	armed = true
	mu.Unlock()
	return s
}

// stuckFsync makes every fsync wait until release, and says on reached that one
// is waiting.
func stuckFsync() (hook, release func(), reached <-chan struct{}) {
	free := make(chan struct{})
	seen := make(chan struct{}, 1)
	var once sync.Once
	return func() {
		select {
		case seen <- struct{}{}:
		default:
		}
		<-free
	}, func() { once.Do(func() { close(free) }) }, seen
}

// writeWAL commits about pages pages to the write-ahead log, a few at a time,
// and calls committed after each commit.
func writeWAL(s *Store, pages int, committed func()) error {
	const perCommit = 50
	for n := 0; n < pages; n += perCommit {
		if _, err := s.db.Exec(`INSERT INTO ckpt_test
			WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ` + strconv.Itoa(perCommit) + `)
			SELECT zeroblob(4000) FROM n`); err != nil {
			return err
		}
		committed()
	}
	return nil
}

// mustWriteWAL fails the test when the writes wait for something.
func mustWriteWAL(t *testing.T, s *Store, pages int) {
	t.Helper()
	done := make(chan error, 1)
	progress := make(chan struct{}, 1)
	go func() {
		done <- writeWAL(s, pages, func() {
			select {
			case progress <- struct{}{}:
			default:
			}
		})
	}()
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			return
		case <-progress:
		// The limit is for one commit: all of them together take long on a
		// busy machine with no write waiting for anything.
		case <-time.After(30 * time.Second):
			t.Fatal("a write waited for a stuck fsync")
		}
	}
}

// walFolded says whether every frame of the log is in the database file.
func walFolded(t *testing.T, s *Store) bool {
	t.Helper()
	var busy, frames, folded int
	if err := s.db.QueryRow(`PRAGMA wal_checkpoint(NOOP)`).Scan(&busy, &frames, &folded); err != nil {
		t.Fatal(err)
	}
	return folded == frames
}

// A checkpoint that is stuck in fsync holds no write: no commit on the write
// connection runs it.
func TestStuckCheckpointDoesNotHoldWrites(t *testing.T) {
	t.Parallel()
	hook, release, reached := stuckFsync()
	s := openSlowSyncStore(t, hook, nil)
	// Runs before the store closes, which waits for the checkpoint.
	t.Cleanup(release)

	mustWriteWAL(t, s, walCheckpointPages+500)
	select {
	case <-reached:
	case <-time.After(30 * time.Second):
		t.Fatal("no checkpoint ran in the background")
	}
	mustWriteWAL(t, s, 500)
	release()
	eventuallyWithin(t, 30*time.Second, "the log is folded into the database", func() bool { return walFolded(t, s) })
}

// Writes far past the checkpoint size keep reusing the same log.
func TestCheckpointsKeepTheWALBounded(t *testing.T) {
	t.Parallel()
	// The passes run between the rounds only. One that fell into a round could
	// fold the log there, and the rest of the round, shorter than the
	// checkpoint size, would then never be folded.
	ticks := make(chan chan struct{})
	s := openSlowSyncStore(t, func() {}, nil, func(o *storeOpen) { o.checkpointTicks = ticks })
	const rounds = 3
	for range rounds {
		mustWriteWAL(t, s, walCheckpointPages+500)
		passed := make(chan struct{})
		ticks <- passed
		<-passed
		if !walFolded(t, s) {
			t.Fatal("the log is not folded into the database")
		}
	}
	// A frame is a 4 KB page and a small header.
	if size, max := walSizeBytes(s.path), int64(2*walCheckpointPages*4200); size > max {
		t.Fatalf("the write-ahead log is %d bytes after %d rounds, want at most %d", size, rounds, max)
	}
}

// A slow checkpoint is logged like any slow background loop.
func TestSlowCheckpointIsLogged(t *testing.T) {
	t.Parallel()
	logs := &syncLogBuffer{}
	s := openSlowSyncStore(t, func() { time.Sleep(250 * time.Millisecond) }, func(event string, kv ...any) {
		fmt.Fprintln(logs, formatLine(time.Now(), event, kv...))
	})
	mustWriteWAL(t, s, walCheckpointPages+500)
	eventuallyWithin(t, 30*time.Second, "a slow line for the checkpoint", func() bool {
		return strings.Contains(logs.String(), "event=slow loop=wal_checkpoint")
	})
}

// Close waits for a running checkpoint, ends the goroutine and checkpoints the
// rest, so the file alone holds every row.
func TestCloseWithARunningCheckpoint(t *testing.T) {
	t.Parallel()
	hook, release, reached := stuckFsync()
	s := openSlowSyncStore(t, hook, nil)
	t.Cleanup(release)
	mustWriteWAL(t, s, walCheckpointPages+500)
	select {
	case <-reached:
	case <-time.After(30 * time.Second):
		t.Fatal("no checkpoint ran in the background")
	}
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	release()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the store did not close")
	}
	select {
	case <-s.db.CheckpointerDone():
	default:
		t.Fatal("the checkpointer still runs")
	}
	if _, err := os.Stat(s.path + "-wal"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the write-ahead log is left over: %v", err)
	}
}

// The vacuum's own checkpoint empties the log even when it meets a background
// one.
func TestVacuumCheckpointWaitsForTheBackgroundOne(t *testing.T) {
	t.Parallel()
	hook, release, reached := stuckFsync()
	// No time limit: a busy machine takes longer than it to end the background
	// checkpoint, and the vacuum's then gives up.
	s := openSlowSyncStore(t, hook, nil, func(o *storeOpen) {
		o.checkpointLimit = func() <-chan time.Time { return nil }
	})
	t.Cleanup(release)
	mustWriteWAL(t, s, walCheckpointPages+500)
	select {
	case <-reached:
	case <-time.After(30 * time.Second):
		t.Fatal("no checkpoint ran in the background")
	}
	tried := make(chan struct{}, 1)
	s.connector.SetObserver(func(st sqlitecache.Statement) {
		if strings.Contains(st.Query, "TRUNCATE") {
			select {
			case tried <- struct{}{}:
			default:
			}
		}
	})
	done := make(chan struct{})
	go func() { s.db.Checkpoint(); close(done) }()
	<-tried
	release()
	<-done
	if size := walSizeBytes(s.path); size != 0 {
		t.Fatalf("the write-ahead log still has %d bytes", size)
	}
}

// BenchmarkWriteWithSlowFsync measures what a write waits for when every fsync
// takes 100 ms. Writes arrive 2 ms apart. Run it with:
//
//	go test ./internal/gateway -run XXX -bench WriteWithSlowFsync -benchtime 1x
func BenchmarkWriteWithSlowFsync(b *testing.B) {
	const writes = 10000
	s := openSlowSyncStore(b, func() { time.Sleep(100 * time.Millisecond) }, nil)
	took := make([]time.Duration, 0, writes)
	tick := time.NewTicker(2 * time.Millisecond)
	defer tick.Stop()
	for range writes {
		<-tick.C
		start := time.Now()
		if _, err := s.db.Exec(`INSERT INTO ckpt_test VALUES (zeroblob(4000))`); err != nil {
			b.Fatal(err)
		}
		took = append(took, time.Since(start))
	}
	slices.Sort(took)
	slow, total := 0, time.Duration(0)
	for _, d := range took {
		if d >= 100*time.Millisecond {
			slow++
			total += d
		}
	}
	b.Logf("writes=%d waited_100ms_or_more=%d total_waited=%v p50=%v p99.9=%v max=%v wal_bytes=%d",
		writes, slow, total.Round(time.Millisecond), took[writes/2], took[writes*999/1000].Round(time.Millisecond), took[writes-1].Round(time.Millisecond), walSizeBytes(s.path))
}
