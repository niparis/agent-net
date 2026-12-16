// Package db is the gateway's storage engine: the SQLite file, its schema and
// migrations, the connections to it, checkpoints and the vacuum. The domain
// queries run on a DB (decision 0233).
//
// A DB has one writer connection and a small pool of read-only connections to
// the same file (decision 0110). With one connection for everything, every read
// waited for every write and for every other read; the gateway was not short of
// CPU, it waited.
//
//   - The writer is one connection (MaxOpenConns 1). Every write, every
//     transaction started with Begin and every statement that is not a plain
//     read runs on it, in the order the callers reach it. A transaction that
//     only reads can ask the pool with BeginRead.
//   - A plain read (a SELECT, VALUES or WITH without a write) outside a
//     transaction runs on a pool connection. WAL gives it the data as of the
//     last commit, so a caller whose write has returned sees it. A read inside
//     a transaction stays on the transaction's connection.
//   - Nothing else changes for the callers: a DB has the methods of *sql.DB
//     that the gateway uses, and sends each call to the right side.
//
// The gateway's read cache stays correct because the connector counts a write
// when it is visible to the pool, at the commit (see sqlitecache.pending).
package db

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/niparis/agent-net/internal/dbfile"
	"github.com/niparis/agent-net/internal/sqlitecache"
	_ "modernc.org/sqlite"
)

// stmtCacheSize is how many prepared statements a connection keeps. The
// gateway runs a few hundred different statements.
const stmtCacheSize = 1024

// writerPragmas holds the writer's settings only. Read connections use
// readerPragmas, with a smaller cache. Both settings are per connection, so
// each connection needs them in its own DSN. SQLite's default page cache is
// 2 MB, far smaller than the database, so most page reads miss it. A negative
// cache_size is in KiB: this allows 64 MB for the writer. temp_store keeps the
// temporary b-trees of sorts in memory too.
const writerPragmas = "&_pragma=cache_size(-65536)&_pragma=temp_store(memory)"

// readerPragmas is the per-connection settings of a read connection. Its page
// cache is 8 MB, not the writer's 64 MB: the pool holds up to four readers, and
// at 64 MB each they took 256 MB on top of the writer, which pushed the machine
// into swap.
const readerPragmas = "&_pragma=cache_size(-8192)&_pragma=temp_store(memory)"

// DB is one open store file.
type DB struct {
	path      string
	connector *sqlitecache.Connector
	w         *sql.DB
	r         atomic.Pointer[sql.DB] // nil until Start: start-up runs on the writer alone
	// checkpointDSN opens the checkpointer's own connection.
	checkpointDSN string
	// ckpt checkpoints the write-ahead log (checkpoint.go). Nil until Start,
	// and for a snapshot.
	ckpt *checkpointer
	// ckptTicks and ckptLimit are Options.CheckpointTicks and CheckpointLimit.
	ckptTicks <-chan chan struct{}
	ckptLimit func() <-chan time.Time
	// vacuumMu guards the weekly schedule of the vacuum.
	vacuumMu   sync.Mutex
	lastVacuum time.Time
}

// Options are the parts of an open that tests replace.
type Options struct {
	// Seed runs on the new or existing file before it is opened. It is nil in
	// every release.
	Seed func(path string) error
	// VFS names the SQLite VFS of the connections that write to disk. Empty is
	// the default; a test passes one with a slow fsync.
	VFS string
	// CheckpointTicks replaces the checkpointer's clock: each value runs one
	// pass, and the channel received is closed when the pass has ended. A test
	// chooses with it where a checkpoint falls between its writes. It is nil in
	// every release.
	CheckpointTicks <-chan chan struct{}
	// CheckpointLimit replaces the clock of Checkpoint: it gives up when the
	// channel fires. It is nil in every release.
	CheckpointLimit func() <-chan time.Time
}

// Open opens the store file at path, or creates it, with the writer alone. Call
// Migrate next, then Start once the start-up writes are done.
func Open(path string, o Options) (*DB, error) {
	// The file is private from the start; SQLite gives -wal and -shm its mode.
	if err := dbfile.Create(path); err != nil {
		return nil, err
	}
	if o.Seed != nil {
		if err := o.Seed(path); err != nil {
			return nil, err
		}
	}
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	if o.VFS != "" {
		dsn += "&vfs=" + o.VFS
	}
	// The checkpointer does this, never a commit (checkpoint.go).
	d, err := openWriter(path, dsn+"&_pragma=wal_autocheckpoint(0)"+writerPragmas)
	if err != nil {
		return nil, err
	}
	d.checkpointDSN = dsn
	d.ckptTicks = o.CheckpointTicks
	if o.CheckpointLimit != nil {
		d.ckptLimit = o.CheckpointLimit
	}
	return d, nil
}

// OpenSnapshot opens a backup snapshot for validation without running a
// migration. Read only, so the snapshot keeps the schema of the release that
// took it and an older binary can be restored from it.
func OpenSnapshot(path string) (*DB, error) {
	return openWriter(path, "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
}

func openWriter(path, dsn string) (*DB, error) {
	// The connection keeps the prepared statements of its recent SQL texts, so
	// the gateway does not parse the same statements again on every call.
	connector, err := sqlitecache.New(dsn, stmtCacheSize)
	if err != nil {
		return nil, err
	}
	w := sql.OpenDB(connector)
	// One connection keeps writes serialized and avoids lock errors. Reads run
	// on a pool of read-only connections that opens in Start.
	w.SetMaxOpenConns(1)
	limit := func() <-chan time.Time { return time.After(checkpointWait) }
	return &DB{path: path, connector: connector, w: w, ckptLimit: limit}, nil
}

// Start ends the start-up: it opens a pool of readers read connections and the
// background checkpointer. readers 0 leaves every read on the writer. Call it
// after the migrations and the repair steps, which run on the writer alone: a
// reader opened earlier could see the schema before it is made.
func (d *DB) Start(readers int, logf func(event string, kv ...any)) error {
	// Fix files that an older version made with the default mode.
	if err := dbfile.Secure(d.path); err != nil {
		return err
	}
	if err := d.openReadPool(readers); err != nil {
		return err
	}
	// Last, so no earlier failure has a goroutine to stop.
	ckpt, err := startCheckpointer(d.checkpointDSN, d.ckptTicks, logf)
	if err != nil {
		return fmt.Errorf("checkpointer: %w", err)
	}
	d.ckpt = ckpt
	return nil
}

func (d *DB) openReadPool(size int) error {
	if size == 0 {
		return nil
	}
	// The file is opened read-only, so a write that reaches the pool by a
	// mistake fails instead of running there. query_only says it again for a
	// connection that the driver opens another way. WAL is already on: the
	// writer set it, and it is a property of the file. The wait for a busy file
	// is the writer's.
	dsn := "file:" + d.path + "?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)" + readerPragmas
	rc, err := d.connector.NewReader(dsn, stmtCacheSize)
	if err != nil {
		return fmt.Errorf("read pool: %w", err)
	}
	rdb := sql.OpenDB(rc)
	rdb.SetMaxOpenConns(size)
	rdb.SetMaxIdleConns(size)
	// Open one connection now, so a file that cannot be read this way is an
	// error at start-up and not at the first read.
	var version int
	if err := rdb.QueryRow(versionQuery).Scan(&version); err != nil {
		rdb.Close()
		return fmt.Errorf("read pool: %w", err)
	}
	d.r.Store(rdb)
	return nil
}

// Path is the store file.
func (d *DB) Path() string { return d.path }

// Connector opens the connections. Its write count says when data read from the
// database may be out of date.
func (d *DB) Connector() *sqlitecache.Connector { return d.connector }

// Writer is the one writer connection.
func (d *DB) Writer() *sql.DB { return d.w }

// Readers is the read pool, or nil while it is not open.
func (d *DB) Readers() *sql.DB { return d.r.Load() }

// Reader returns the pool that runs query, or the writer.
func (d *DB) Reader(query string) *sql.DB {
	if r := d.r.Load(); r != nil && sqlitecache.IsRead(query) {
		return r
	}
	return d.w
}

// Conn returns the writer connection, the one every write waits for.
func (d *DB) Conn(ctx context.Context) (*sql.Conn, error) { return d.w.Conn(ctx) }

func (d *DB) Exec(query string, args ...any) (sql.Result, error) {
	return d.w.Exec(query, args...)
}

func (d *DB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return d.w.ExecContext(ctx, query, args...)
}

func (d *DB) Query(query string, args ...any) (*sql.Rows, error) {
	return d.Reader(query).Query(query, args...)
}

func (d *DB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return d.Reader(query).QueryContext(ctx, query, args...)
}

func (d *DB) QueryRow(query string, args ...any) *sql.Row {
	return d.Reader(query).QueryRow(query, args...)
}

func (d *DB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return d.Reader(query).QueryRowContext(ctx, query, args...)
}

// PrepareContext routes like the other reads and writes. The code sqlc
// generates declares it in the interface it takes.
func (d *DB) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	return d.Reader(query).PrepareContext(ctx, query)
}

func (d *DB) Begin() (*sql.Tx, error) { return d.w.Begin() }

// BeginRead starts a transaction that only reads: several statements see one
// snapshot without waiting for the writer. It runs on the writer while the
// pool is not open. End it with Rollback.
func (d *DB) BeginRead() (*sql.Tx, error) {
	return d.BeginReadContext(context.Background())
}

// BeginReadContext is BeginRead with a context: a read recorder in it takes the
// statements of the transaction.
func (d *DB) BeginReadContext(ctx context.Context) (*sql.Tx, error) {
	if r := d.r.Load(); r != nil {
		return r.BeginTx(ctx, nil)
	}
	return d.w.BeginTx(ctx, nil)
}

func (d *DB) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	return d.w.BeginTx(ctx, opts)
}

// Close stops the checkpointer, then closes the pool and then the writer. The
// writer closes last, so the last connection to the file checkpoints it.
func (d *DB) Close() error {
	if d.ckpt != nil {
		d.ckpt.close()
	}
	if r := d.r.Swap(nil); r != nil {
		r.Close()
	}
	return d.w.Close()
}
