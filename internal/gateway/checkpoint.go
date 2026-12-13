package gateway

import (
	"database/sql"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/diagnostics"
)

// The write connection never checkpoints (wal_autocheckpoint=0): a checkpoint
// fsyncs, and on a busy disk every write waited behind that fsync. One
// goroutine checkpoints on a connection of its own instead. A PASSIVE
// checkpoint takes no write lock, so a slow fsync delays only this goroutine.
//
// The price: the log is reused only once all of it is in the database file, so
// it grows for as long as writes never pause for one checkpoint. Holding the
// writer to catch up would bound it and bring the wait back.
const (
	// walCheckpointPages is how long the log gets before it is checkpointed.
	// SQLite fsyncs the header of a reused log on the write connection, so a
	// longer log means fewer fsyncs there.
	walCheckpointPages = 4000
	walCheckpointPoll  = time.Second
)

type checkpointer struct {
	db   *sql.DB
	stop chan struct{}
	done chan struct{}
	once sync.Once
}

// startCheckpointer opens dsn and checkpoints it until close.
func startCheckpointer(dsn string, logf func(event string, kv ...any)) (*checkpointer, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	c := &checkpointer{db: db, stop: make(chan struct{}), done: make(chan struct{})}
	// Connect now, so a file that cannot be opened fails the start.
	if _, _, err := c.walCheckpoint("NOOP"); err != nil {
		db.Close()
		return nil, err
	}
	go c.run(logf)
	return c, nil
}

// walCheckpoint runs one checkpoint and returns the frames in the log and how
// many of them are in the database file. NOOP only reads the two numbers.
func (c *checkpointer) walCheckpoint(mode string) (frames, folded int, err error) {
	var busy int
	err = c.db.QueryRow(`PRAGMA wal_checkpoint(`+mode+`)`).Scan(&busy, &frames, &folded)
	return frames, folded, err
}

func (c *checkpointer) run(logf func(event string, kv ...any)) {
	defer close(c.done)
	tick := time.NewTicker(walCheckpointPoll)
	defer tick.Stop()
	var failure string // the last one logged, so a lasting fault is one line
	for {
		select {
		case <-c.stop:
			return
		case <-tick.C:
		}
		err := c.pass(logf)
		if err == nil {
			failure = ""
		} else if failure != err.Error() {
			failure = err.Error()
			logf("error", "where", "wal checkpoint", "err", err)
		}
	}
}

// pass checkpoints a long log. The second round takes what was committed during
// the first: the log is reused only when all of it is in the database file.
func (c *checkpointer) pass(logf func(event string, kv ...any)) error {
	for range 2 {
		frames, folded, err := c.walCheckpoint("NOOP")
		if err != nil || frames < walCheckpointPages || folded >= frames {
			return err
		}
		start := time.Now()
		_, _, err = c.walCheckpoint("PASSIVE")
		diagnostics.Slow(start, func(ms int64) { logf("slow", "loop", "wal_checkpoint", "ms", ms, "frames", frames) })
		if err != nil {
			return err
		}
	}
	return nil
}

// close waits for a running checkpoint and ends the goroutine.
func (c *checkpointer) close() {
	c.once.Do(func() {
		close(c.stop)
		<-c.done
		c.db.Close()
	})
}
