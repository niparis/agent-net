package db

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
	// CheckpointPages is how long the log gets before it is checkpointed.
	// SQLite fsyncs the header of a reused log on the write connection, so a
	// longer log means fewer fsyncs there.
	CheckpointPages   = 4000
	walCheckpointPoll = time.Second
	// checkpointWait is how long Checkpoint waits for a busy database.
	checkpointWait = 5 * time.Second
)

type checkpointer struct {
	db   *sql.DB
	stop chan struct{}
	done chan struct{}
	once sync.Once
}

// startCheckpointer opens dsn and checkpoints it until close. A nil ticks
// means a pass every walCheckpointPoll.
func startCheckpointer(dsn string, ticks <-chan chan struct{}, logf func(event string, kv ...any)) (*checkpointer, error) {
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
	go c.run(ticks, logf)
	return c, nil
}

// walCheckpoint runs one checkpoint and returns the frames in the log and how
// many of them are in the database file. NOOP only reads the two numbers.
func (c *checkpointer) walCheckpoint(mode string) (frames, folded int, err error) {
	var busy int
	err = c.db.QueryRow(`PRAGMA wal_checkpoint(`+mode+`)`).Scan(&busy, &frames, &folded)
	return frames, folded, err
}

func (c *checkpointer) run(ticks <-chan chan struct{}, logf func(event string, kv ...any)) {
	defer close(c.done)
	var clock <-chan time.Time
	if ticks == nil {
		tick := time.NewTicker(walCheckpointPoll)
		defer tick.Stop()
		clock = tick.C
	}
	var failure string // the last one logged, so a lasting fault is one line
	for {
		var passed chan struct{}
		select {
		case <-c.stop:
			return
		case <-clock:
		case passed = <-ticks:
		}
		err := c.pass(logf)
		if err == nil {
			failure = ""
		} else if failure != err.Error() {
			failure = err.Error()
			logf("error", "where", "wal checkpoint", "err", err)
		}
		if passed != nil {
			close(passed)
		}
	}
}

// pass checkpoints a long log. The second round takes what was committed during
// the first: the log is reused only when all of it is in the database file.
func (c *checkpointer) pass(logf func(event string, kv ...any)) error {
	for range 2 {
		frames, folded, err := c.walCheckpoint("NOOP")
		if err != nil || frames < CheckpointPages || folded >= frames {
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

// halt tells the goroutine to end.
func (c *checkpointer) halt() { c.once.Do(func() { close(c.stop) }) }

// close waits for a running checkpoint and ends the goroutine.
func (c *checkpointer) close() {
	c.halt()
	<-c.done
	c.db.Close()
}

// TruncateWAL runs one checkpoint that empties the write-ahead log. busy says
// that another connection held it back, so part of the log is left.
func (d *DB) TruncateWAL() (busy bool, err error) {
	var b, frames, folded int
	err = d.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&b, &frames, &folded)
	return b != 0, err
}

// Checkpoint folds the write-ahead log into the database and empties it. It is
// best effort: a database that stays busy keeps its log. It waits for a running
// background checkpoint, which SQLite answers with busy and no wait of its own.
func (d *DB) Checkpoint() {
	giveUp := d.ckptLimit()
	for {
		busy, err := d.TruncateWAL()
		if err != nil || !busy {
			return
		}
		select {
		case <-giveUp:
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// CheckpointerDone is closed once the background checkpointer has ended. Nil
// before Start.
func (d *DB) CheckpointerDone() <-chan struct{} {
	if d.ckpt == nil {
		return nil
	}
	return d.ckpt.done
}

// ckptExitWait is how long CloseForExit gives an idle checkpointer to end.
const ckptExitWait = 100 * time.Millisecond

// CloseForExit closes the store of a process that is ending. It runs no
// checkpoint and waits for none: a checkpoint fsyncs, which on a busy disk can
// take seconds, and no machine has a gateway while the stop lasts. The log stays
// on disk and the next open reads it. Use Close when the database file alone
// must hold every row, as a backup does.
//
// SQLite checkpoints when the last connection to a file closes. The read pool
// cannot write, so it closes last and the others find the file still open.
func (d *DB) CloseForExit() error {
	ckptEnded := false
	if d.ckpt != nil {
		d.ckpt.halt()
		select {
		case <-d.ckpt.done:
			ckptEnded = true
		case <-time.After(ckptExitWait):
			// Stuck in an fsync. The process ends under it.
		}
	}
	err := d.w.Close()
	if ckptEnded {
		d.ckpt.db.Close()
	}
	if r := d.r.Swap(nil); r != nil {
		r.Close()
	}
	return err
}
