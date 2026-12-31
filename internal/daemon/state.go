package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/dbfile"
	"github.com/niparis/agent-net/internal/protocol"
	_ "modernc.org/sqlite"
)

// state is the daemon's small local database: delivered message IDs (to
// remove duplicates) and the outbox of sends made while the gateway was away.
type state struct {
	db           *sql.DB
	assessmentMu sync.Mutex
}

// columnMigration is one column a table gains when a database from an older
// version opens. afterAdd runs once, right after the column is added, to fill
// the rows that were there before it.
type columnMigration struct {
	table, name, spec, afterAdd string
}

// stateColumns are the columns the daemon database gained after its tables
// shipped. The order is the order a table gains them in.
var stateColumns = []columnMigration{
	// A Claude message Claude Code holds for review is recorded on its
	// delivery row, so a daemon restart does not report it again and a later
	// release can be told from a first delivery. The frame columns describe
	// what Claude Code sees: its reply socket, the size and first line in a
	// hold notice, and the exact frame content a release writes back.
	{"claude_deliveries", "held_at", "held_at INTEGER NOT NULL DEFAULT 0", ""},
	{"claude_deliveries", "released_at", "released_at INTEGER NOT NULL DEFAULT 0", ""},
	{"claude_deliveries", "frame", "frame TEXT NOT NULL DEFAULT ''", ""},
	{"claude_deliveries", "reply_sock", "reply_sock TEXT NOT NULL DEFAULT ''", ""},
	{"claude_deliveries", "preview", "preview TEXT NOT NULL DEFAULT ''", ""},
	{"claude_deliveries", "frame_lines", "frame_lines INTEGER NOT NULL DEFAULT 0", ""},
	{"claude_deliveries", "frame_chars", "frame_chars INTEGER NOT NULL DEFAULT 0", ""},
	{"claude_deliveries", "frame_chars16", "frame_chars16 INTEGER NOT NULL DEFAULT 0", ""},
	{"claude_deliveries", "frame_hash", "frame_hash TEXT NOT NULL DEFAULT ''", ""},
	{"claude_deliveries", "held_entry", "held_entry TEXT NOT NULL DEFAULT ''", ""},
	{"cleanup_worktrees", "harness", "harness TEXT NOT NULL DEFAULT ''", ""},
	{"cleanup_worktrees", "retain_until", "retain_until INTEGER NOT NULL DEFAULT 0", ""},
	{"cleanup_worktrees", "dirty_logged_at", "dirty_logged_at INTEGER NOT NULL DEFAULT 0", ""},
	{"cleanup_worktrees", "retain_head", "retain_head TEXT NOT NULL DEFAULT ''", ""},
	{"cleanup_worktrees", "held_until", "held_until INTEGER NOT NULL DEFAULT 0", ""},
	// A database from before the notes line shared the charter row gains the
	// column. An older row keeps "" and so has no notes hash yet.
	{"charter_sent", "notes_hash", "notes_hash TEXT NOT NULL DEFAULT ''", ""},
	// harness_ref is what a harness needs to find its worker again: the
	// background session ID of a Claude worker, the address of a Codex one.
	{"workers", "harness_ref", "harness_ref TEXT NOT NULL DEFAULT ''", ""},
	// state is the delivery record of a message (decision 0053). A table with
	// only delivered messages keeps them delivered.
	{"delivered", "state", "state TEXT NOT NULL DEFAULT 'delivered'", ""},
	// task_text is the short task line shown for a worker. resumable is 1 for
	// a worker that ended after its hand-back and whose harness session is
	// kept, so a message from its owner can start it again. reported says the
	// gateway has been told that it ended.
	{"workers", "run_generation", "run_generation INTEGER NOT NULL DEFAULT 0", ""},
	{"workers", "task_text", "task_text TEXT NOT NULL DEFAULT ''", ""},
	{"workers", "failure", "failure TEXT NOT NULL DEFAULT ''", ""},
	{"workers", "title", "title TEXT NOT NULL DEFAULT ''", ""},
	{"workers", "resumable", "resumable INTEGER NOT NULL DEFAULT 0", ""},
	{"workers", "reported", "reported INTEGER NOT NULL DEFAULT 0", ""},
	{"workers", "task_full", "task_full TEXT NOT NULL DEFAULT ''", ""},
	{"workers", "permissions", "permissions TEXT NOT NULL DEFAULT ''", ""},
	{"workers", "done_partial", "done_partial INTEGER NOT NULL DEFAULT 0", ""},
	{"workers", "continue_count", "continue_count INTEGER NOT NULL DEFAULT 0", ""},
	{"workers", "fix_count", "fix_count INTEGER NOT NULL DEFAULT 0", ""},
	{"workers", "continue_run", "continue_run INTEGER NOT NULL DEFAULT 0", ""},
	{"workers", "fix_run", "fix_run INTEGER NOT NULL DEFAULT 0", ""},
	{"workers", "pending_handback", "pending_handback INTEGER NOT NULL DEFAULT 0", ""},
	{"workers", "pending_partial", "pending_partial INTEGER NOT NULL DEFAULT 0", ""},
	{"workers", "difficulty_asked", "difficulty_asked TEXT NOT NULL DEFAULT ''", ""},
	{"workers", "difficulty_used", "difficulty_used TEXT NOT NULL DEFAULT ''", ""},
	{"workers", "touches", "touches TEXT NOT NULL DEFAULT ''", ""},
	{"workers", "auto_continue", "auto_continue INTEGER NOT NULL DEFAULT 1", ""},
	{"workers", "auto_continue_count", "auto_continue_count INTEGER NOT NULL DEFAULT 0", ""},
	{"workers", "auto_continue_run", "auto_continue_run INTEGER NOT NULL DEFAULT 0", ""},
	{"workers", "task_id", "task_id TEXT NOT NULL DEFAULT ''", ""},
	{"workers", "midrun_count", "midrun_count INTEGER NOT NULL DEFAULT 0", ""},
	{"workers", "midrun_run", "midrun_run INTEGER NOT NULL DEFAULT 0", ""},
	{"workers", "notice_since_request", "notice_since_request INTEGER NOT NULL DEFAULT 0", ""},
	{"workers", "change_id", "change_id TEXT NOT NULL DEFAULT ''", ""},
	{"workers", "fixes", "fixes TEXT NOT NULL DEFAULT ''", ""},
	{"workers", "run_evidence", "run_evidence TEXT NOT NULL DEFAULT 'null'", ""},
	// A row from before midrun_seen was kept has a task and so has seen one.
	{"workers", "midrun_seen", "midrun_seen INTEGER NOT NULL DEFAULT 0", `UPDATE workers SET midrun_seen=1 WHERE task_msg<>''`},
	{"workers", "owner_name", "owner_name TEXT NOT NULL DEFAULT ''", ""},
	{"cto", "graph_after", "graph_after INTEGER NOT NULL DEFAULT 0", ""},
	{"cto", "claude_session_id", "claude_session_id TEXT NOT NULL DEFAULT ''", ""},
	{"cto", "claude_graph_after", "claude_graph_after INTEGER NOT NULL DEFAULT 0", ""},
	{"cto", "active_harness", "active_harness TEXT NOT NULL DEFAULT 'opencode'", ""},
	{"cto", "opencode_model", "opencode_model TEXT NOT NULL DEFAULT ''", ""},
	{"cto", "claude_model", "claude_model TEXT NOT NULL DEFAULT ''", ""},
	{"cto", "models_migrated", "models_migrated INTEGER NOT NULL DEFAULT 0", ""},
	{"cto", "models", "models TEXT NOT NULL DEFAULT ''", ""},
	{"cto", "active_model", "active_model TEXT NOT NULL DEFAULT ''", ""},
	{"cto", "conversations_migrated", "conversations_migrated INTEGER NOT NULL DEFAULT 0", ""},
	{"cto", "codex_model", "codex_model TEXT NOT NULL DEFAULT ''", ""},
	{"cto", "stopped_by_owner", "stopped_by_owner INTEGER NOT NULL DEFAULT 0", ""},
	{"cto", "running_at_stop", "running_at_stop TEXT NOT NULL DEFAULT ''", ""},
	{"cto_actions", "harness", "harness TEXT NOT NULL DEFAULT 'opencode'", ""},
	// Before per-harness model settings, opencode_model remembered the model
	// last applied to the live OpenCode conversation.
	{"cto", "opencode_last_model", "opencode_last_model TEXT NOT NULL DEFAULT ''", `UPDATE cto SET opencode_last_model=opencode_model`},
	// ended_at records when an ended worker last finished, so workers.keep_days
	// measures from the last end instead of the original start.
	{"workers", "ended_at", "ended_at INTEGER NOT NULL DEFAULT 0", ""},
}

func openState(dir string) (*state, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "daemon.db")
	// Private from the start; SQLite gives -wal and -shm the mode of this file.
	if err := dbfile.Create(path); err != nil {
		return nil, err
	}
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
CREATE TABLE IF NOT EXISTS notification_sent (session_id TEXT PRIMARY KEY, at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS claude_mouse_notice (key TEXT PRIMARY KEY, at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS mcp_repair (native TEXT PRIMARY KEY, restarted_at INTEGER NOT NULL DEFAULT 0, posted_at INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS settings_snapshot (id INTEGER PRIMARY KEY CHECK(id=1), revision INTEGER NOT NULL, payload TEXT NOT NULL CHECK(json_valid(payload)), received_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS owner_preferences (key TEXT PRIMARY KEY, value INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS cto (id INTEGER PRIMARY KEY CHECK(id=1), session_id TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS cto_network (id INTEGER PRIMARY KEY CHECK(id=1), session_id TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS cto_actions (id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL, text TEXT NOT NULL, at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS cto_history (id INTEGER PRIMARY KEY AUTOINCREMENT, harness TEXT NOT NULL, session_id TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL, at INTEGER NOT NULL, payload TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS cto_history_harness ON cto_history(harness,kind,id);
CREATE TABLE IF NOT EXISTS session_conversations (session_id TEXT NOT NULL, harness TEXT NOT NULL, native_id TEXT NOT NULL DEFAULT '', updated_at INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(session_id, harness));
CREATE TABLE IF NOT EXISTS cto_placements (purpose TEXT PRIMARY KEY, placement TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS delivered (message_id TEXT PRIMARY KEY, at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS outbox (seq INTEGER PRIMARY KEY AUTOINCREMENT, payload TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS worker_assessment_outbox (run_id TEXT PRIMARY KEY, payload TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS start_outcome_outbox (key TEXT PRIMARY KEY, kind TEXT NOT NULL, payload TEXT NOT NULL CHECK(json_valid(payload)), ready INTEGER NOT NULL DEFAULT 0, at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS worker_idle_notice (worker_id TEXT PRIMARY KEY, since INTEGER NOT NULL, notice_key TEXT NOT NULL, report TEXT NOT NULL DEFAULT '', sent INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS worker_no_restart (session_id TEXT PRIMARY KEY, why TEXT NOT NULL, at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS worker_lost_notice (worker_id TEXT PRIMARY KEY, run_generation INTEGER NOT NULL DEFAULT 0, sent INTEGER NOT NULL DEFAULT 0, wip_sha TEXT NOT NULL DEFAULT '', wip_sent INTEGER NOT NULL DEFAULT 0);
DROP TABLE IF EXISTS inventory_scan;
DROP TABLE IF EXISTS disk_alert;
DROP TABLE IF EXISTS cto_deliveries;
DROP TABLE IF EXISTS cto_proposal_carry;
DROP TABLE IF EXISTS cto_proposals;
DROP TABLE IF EXISTS cto_proposal_messages;
CREATE TABLE IF NOT EXISTS session_activity (harness TEXT NOT NULL, native_id TEXT NOT NULL, at INTEGER NOT NULL, PRIMARY KEY (harness, native_id));
CREATE TABLE IF NOT EXISTS session_announced (harness TEXT NOT NULL, native_id TEXT NOT NULL, at INTEGER NOT NULL, PRIMARY KEY (harness, native_id));
CREATE TABLE IF NOT EXISTS charter_sent (session_id TEXT PRIMARY KEY, hash TEXT NOT NULL, notes_hash TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS session_owner_stopped (harness TEXT NOT NULL, native_id TEXT NOT NULL, at_ms INTEGER NOT NULL, PRIMARY KEY (harness, native_id));
CREATE TABLE IF NOT EXISTS claude_resume_sources (session_key TEXT PRIMARY KEY, source_native TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS cleanup_sessions (marker TEXT PRIMARY KEY, session_id TEXT NOT NULL, ended_at INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS cleanup_sessions_session ON cleanup_sessions(session_id);
CREATE TABLE IF NOT EXISTS cleanup_worktrees (
 worker_id TEXT PRIMARY KEY, project TEXT NOT NULL, path TEXT NOT NULL,
 branch TEXT NOT NULL, ended_at INTEGER NOT NULL, harness TEXT NOT NULL DEFAULT '');
DROP TABLE IF EXISTS worker_visual_reports;
CREATE TABLE IF NOT EXISTS workers (
	id TEXT PRIMARY KEY, harness TEXT NOT NULL, project TEXT NOT NULL, path TEXT NOT NULL,
	model TEXT NOT NULL DEFAULT '', owner TEXT NOT NULL, owner_name TEXT NOT NULL DEFAULT '', native_id TEXT NOT NULL DEFAULT '',
	session_id TEXT NOT NULL DEFAULT '', pid INTEGER NOT NULL, pgid INTEGER NOT NULL,
	start_token TEXT NOT NULL, started_at INTEGER NOT NULL, last_active INTEGER NOT NULL,
	ended_reason TEXT NOT NULL DEFAULT '',
	main_path TEXT NOT NULL DEFAULT '', worktree TEXT NOT NULL DEFAULT '', branch TEXT NOT NULL DEFAULT '',
	base TEXT NOT NULL DEFAULT '', task_msg TEXT NOT NULL DEFAULT '', done_status TEXT NOT NULL DEFAULT '',
	task_text TEXT NOT NULL DEFAULT '')`)
	if err == nil {
		_, err = db.Exec(costSchema)
	}
	if err == nil {
		_, err = db.Exec(claudeDeliveriesSchema)
	}
	// A row from a build before frames were described has frame "", so no hold
	// or release can be tied to it. Filling that column here would run a write
	// at every start; a notice for such a row is logged and marks nothing.
	if err == nil {
		_, err = db.Exec(firstMessagesSchema)
	}
	if err == nil {
		_, err = db.Exec(`DROP TABLE IF EXISTS held_starts`)
	}
	if err == nil {
		err = dropWorkerQueue(db)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	if err := ensureColumns(db, stateColumns); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(`INSERT OR IGNORE INTO cto(id,session_id) VALUES(1,'')`); err != nil {
		db.Close()
		return nil, err
	}
	if err := copyCTOConversations(db); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(agyMainsSchema); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(agyTypedSchema); err != nil {
		db.Close()
		return nil, err
	}
	for _, col := range agyMainsColumns {
		if _, err := ensureColumnSpec(db, "agy_main_sessions", col.name, col.spec); err != nil {
			db.Close()
			return nil, err
		}
	}
	// Fix files that an older version made with the default mode.
	if err := dbfile.Secure(path); err != nil {
		db.Close()
		return nil, err
	}
	return &state{db: db}, nil
}

// ensureColumnSpec adds a column to a table when the table does not have it
// yet, and reports whether it added it.
func ensureColumnSpec(db *sql.DB, table, name, spec string) (bool, error) {
	var has int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, name).Scan(&has); err != nil {
		return false, err
	}
	if has != 0 {
		return false, nil
	}
	if _, err := db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + spec); err != nil {
		return false, err
	}
	return true, nil
}

// ensureColumns adds every missing column in order, then runs the backfill of
// each column it added.
func ensureColumns(db *sql.DB, cols []columnMigration) error {
	for _, col := range cols {
		added, err := ensureColumnSpec(db, col.table, col.name, col.spec)
		if err != nil {
			return err
		}
		if added && col.afterAdd != "" {
			if _, err := db.Exec(col.afterAdd); err != nil {
				return err
			}
		}
	}
	return nil
}

// queryMap reads a whole table into a map. The map is empty, not nil, when
// the table is empty.
func queryMap[K comparable, V any](db *sql.DB, query string, scanRow func(func(...any) error) (K, V, error), args ...any) (map[K]V, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[K]V{}
	for rows.Next() {
		k, v, err := scanRow(rows.Scan)
		if err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// querySlice reads every row of a query into a slice.
func querySlice[T any](db *sql.DB, query string, scanRow func(func(...any) error) (T, error), args ...any) ([]T, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		v, err := scanRow(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// copyCTOConversations copies the CTO's old conversation columns into
// session_conversations once (decision 0171). A database last opened after the
// move keeps the flag, so a conversation cleared since is not brought back.
func copyCTOConversations(db *sql.DB) error {
	var done int
	if err := db.QueryRow(`SELECT conversations_migrated FROM cto WHERE id=1`).Scan(&done); err != nil {
		return err
	}
	if done != 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT OR IGNORE INTO session_conversations(session_id,harness,native_id,updated_at)
SELECT ` + ctoKeySQL + `,'opencode',session_id,0 FROM cto WHERE id=1 AND session_id<>''`); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO session_conversations(session_id,harness,native_id,updated_at)
SELECT ` + ctoKeySQL + `,'claude',claude_session_id,0 FROM cto WHERE id=1 AND claude_session_id<>''`); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE cto SET conversations_migrated=1 WHERE id=1`); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *state) close() error { return s.db.Close() }

// mouseNoticeAt is when the Claude mouse problem key was last reported.
func (s *state) mouseNoticeAt(key string) (time.Time, bool, error) {
	var at int64
	err := s.db.QueryRow(`SELECT at FROM claude_mouse_notice WHERE key=?`, key).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return time.Unix(at, 0), true, nil
}

// setMouseNotice records the report across daemon restarts.
func (s *state) setMouseNotice(key string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO claude_mouse_notice(key,at) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET at=excluded.at`, key, at.Unix())
	return err
}

// mcpRepairs reads every session the daemon already restarted or reported, so
// a daemon restart neither restarts nor reports it again.
func (s *state) mcpRepairs() (map[string]*mcpRepairState, error) {
	return queryMap(s.db, `SELECT native,restarted_at,posted_at FROM mcp_repair`, func(scan func(...any) error) (string, *mcpRepairState, error) {
		var native string
		var restarted, posted int64
		if err := scan(&native, &restarted, &posted); err != nil {
			return "", nil, err
		}
		repair := &mcpRepairState{}
		if restarted > 0 {
			repair.restartedAt = time.Unix(restarted, 0)
		}
		if posted > 0 {
			repair.posted = true
		}
		return native, repair, nil
	})
}

// setMCPRestarted records the one restart attempt before it starts, so a
// daemon that dies during it does not try a second time.
func (s *state) setMCPRestarted(native string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO mcp_repair(native,restarted_at) VALUES(?,?) ON CONFLICT(native) DO UPDATE SET restarted_at=excluded.restarted_at`, native, at.Unix())
	return err
}

// setMCPRepairPosted records that the one notice was logged, so a daemon
// restart does not log it again.
func (s *state) setMCPRepairPosted(native string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO mcp_repair(native,posted_at) VALUES(?,?) ON CONFLICT(native) DO UPDATE SET posted_at=excluded.posted_at`, native, at.Unix())
	return err
}

// sessionActivity loads when each known session last did something, keyed by
// harness and native ID. It survives a daemon restart: a restart must not make
// an idle session look active.
func (s *state) sessionActivity() (map[string]time.Time, error) {
	return queryMap(s.db, `SELECT harness, native_id, at FROM session_activity`, func(scan func(...any) error) (string, time.Time, error) {
		var harness, native string
		var at int64
		if err := scan(&harness, &native, &at); err != nil {
			return "", time.Time{}, err
		}
		return key(harness, native), time.Unix(0, at), nil
	})
}

// sessionAnnounced loads which sessions have announced a task, keyed by
// harness and native ID. It survives a daemon restart: a session that
// announced must not get the reminder again.
func (s *state) sessionAnnounced() (map[string]bool, error) {
	return queryMap(s.db, `SELECT harness, native_id FROM session_announced`, func(scan func(...any) error) (string, bool, error) {
		var harness, native string
		if err := scan(&harness, &native); err != nil {
			return "", false, err
		}
		return key(harness, native), true, nil
	})
}

// saveSessionAnnounced records that a session announced a task.
func (s *state) saveSessionAnnounced(harness, native string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO session_announced (harness, native_id, at) VALUES (?,?,?)
		ON CONFLICT (harness, native_id) DO NOTHING`, harness, native, at.Unix())
	return err
}

// charterSents loads what each session was last sent: the hash of the charter
// block and of the notes line in the same row.
func (s *state) charterSents() (map[string]charterSent, error) {
	return queryMap(s.db, `SELECT session_id, hash, notes_hash FROM charter_sent`, func(scan func(...any) error) (string, charterSent, error) {
		var sid string
		var sent charterSent
		if err := scan(&sid, &sent.charter, &sent.notes); err != nil {
			return "", charterSent{}, err
		}
		return sid, sent, nil
	})
}

// saveCharterSent records the block and the notes line last sent to a session.
func (s *state) saveCharterSent(session, hash, notesHash string) error {
	_, err := s.db.Exec(`INSERT INTO charter_sent (session_id, hash, notes_hash) VALUES (?,?,?)
		ON CONFLICT (session_id) DO UPDATE SET hash=excluded.hash, notes_hash=excluded.notes_hash`,
		session, hash, notesHash)
	return err
}

// clearCharterSent forgets the block of a session, so its next prompt gets the
// full block again.
func (s *state) clearCharterSent(session string) error {
	_, err := s.db.Exec(`DELETE FROM charter_sent WHERE session_id=?`, session)
	return err
}

// saveSessionActivity keeps the newer of the stored and given time.
func (s *state) saveSessionActivity(harness, native string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO session_activity (harness, native_id, at) VALUES (?,?,?)
		ON CONFLICT (harness, native_id) DO UPDATE SET at=MAX(session_activity.at, excluded.at)`,
		harness, native, at.UnixNano())
	return err
}

// saveOwnerStopped records that the owner stopped a session whose conversation
// stays loaded in a shared server. at is in Unix milliseconds, the clock the
// OpenCode plugin uses for the last turn.
func (s *state) saveOwnerStopped(harness, native string, at int64) error {
	_, err := s.db.Exec(`INSERT INTO session_owner_stopped (harness, native_id, at_ms) VALUES (?,?,?)
		ON CONFLICT (harness, native_id) DO UPDATE SET at_ms=excluded.at_ms`, harness, native, at)
	return err
}

// ownerStops is every stop of the owner that nothing lifted yet, by session
// key, in Unix milliseconds.
func (s *state) ownerStops() (map[string]int64, error) {
	return queryMap(s.db, `SELECT harness, native_id, at_ms FROM session_owner_stopped`, func(scan func(...any) error) (string, int64, error) {
		var harness, native string
		var at int64
		if err := scan(&harness, &native, &at); err != nil {
			return "", 0, err
		}
		return key(harness, native), at, nil
	})
}

func (s *state) clearOwnerStopped(harness, native string) error {
	_, err := s.db.Exec(`DELETE FROM session_owner_stopped WHERE harness=? AND native_id=?`, harness, native)
	return err
}

// Delivery record states, one row per message ID in the delivered table
// (decision 0053). A record moves from injecting to one of the other three;
// delivered is final.
const (
	// deliveryInjecting is written before the write to the harness. A record
	// still in this state after a restart means the daemon stopped during
	// the write: the message may have arrived.
	deliveryInjecting = "injecting"
	// deliveryDelivered: the harness confirmed the message.
	deliveryDelivered = "delivered"
	// deliveryUnconfirmed: the write started but failed or was not
	// confirmed. The message may have arrived, so it is not written again.
	deliveryUnconfirmed = "unconfirmed"
	// deliveryFailed: a known failure before anything reached the harness.
	// A later push may try again.
	deliveryFailed = "failed"
)

// The details sent to the gateway when a push finds a record that may have
// reached the harness already. The gateway shows them with state failed.
const (
	detailStoppedWhileDelivering = "may have arrived: the daemon stopped while delivering"
	detailEarlierUnconfirmed     = "may have arrived: an earlier write failed after connecting"
)

func (s *state) isDelivered(id string) bool {
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM delivered WHERE message_id = ? AND state = ?`, id, deliveryDelivered).Scan(&n)
	return n > 0
}

// deliveryState returns the delivery record of a message, if there is one.
func (s *state) deliveryState(id string) (string, bool) {
	st, ok, _ := s.readDeliveryState(id)
	return st, ok
}

func (s *state) readDeliveryState(id string) (string, bool, error) {
	return s.readDeliveryStateCtx(context.Background(), id)
}

func (s *state) readDeliveryStateCtx(ctx context.Context, id string) (string, bool, error) {
	var st string
	err := s.db.QueryRowContext(ctx, `SELECT state FROM delivered WHERE message_id = ?`, id).Scan(&st)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return st, err == nil, err
}

// setDeliveryState writes the record of a message. A delivered record is
// never changed.
func (s *state) setDeliveryState(ctx context.Context, id, st string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO delivered (message_id, at, state) VALUES (?,?,?)
		ON CONFLICT (message_id) DO UPDATE SET state=excluded.state, at=excluded.at WHERE delivered.state != ?`,
		id, time.Now().Unix(), st, deliveryDelivered)
	return err
}

// beginDelivery records that the daemon is about to write the message to
// its harness. It must be called, and succeed, before that write.
func (s *state) beginDelivery(id string) error {
	return s.setDeliveryState(context.Background(), id, deliveryInjecting)
}

func (s *state) markDelivered(id string) error {
	return s.markDeliveredCtx(context.Background(), id)
}

func (s *state) markDeliveredCtx(ctx context.Context, id string) error {
	return s.setDeliveryState(ctx, id, deliveryDelivered)
}

func (s *state) markDeliveryFailed(id string) error {
	return s.setDeliveryState(context.Background(), id, deliveryFailed)
}

func (s *state) markDeliveryUnconfirmed(id string) error {
	return s.setDeliveryState(context.Background(), id, deliveryUnconfirmed)
}

// clearDelivery removes an injecting record when the adapter only queued the
// message in memory: nothing reached the harness, and a push after a restart
// must deliver it.
func (s *state) clearDelivery(id string) error {
	_, err := s.db.Exec(`DELETE FROM delivered WHERE message_id = ? AND state = ?`, id, deliveryInjecting)
	return err
}

// deliveredMargin is how long a delivery record outlives its message. The
// record is a duplicate check, but keeping it past the message expiry means a
// message that is still alive can never be accepted twice.
const deliveredMargin = 7 * 24 * time.Hour

// pruneDelivered deletes delivery records, in any state, older than the
// message expiry plus deliveredMargin. It returns how many rows went.
func (s *state) pruneDelivered(now time.Time) (int64, error) {
	cutoff := now.Add(-(protocol.DefaultTTL + deliveredMargin)).Unix()
	res, err := s.db.Exec(`DELETE FROM delivered WHERE at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *state) enqueue(payload []byte) error {
	_, err := s.db.Exec(`INSERT INTO outbox (payload) VALUES (?)`, string(payload))
	return err
}

func (s *state) outboxLen() int {
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM outbox`).Scan(&n)
	return n
}

type queued struct {
	seq int64
	msg protocol.MsgSend
}

func (s *state) outbox() ([]queued, error) {
	rows, err := s.db.Query(`SELECT seq, payload FROM outbox ORDER BY seq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []queued
	for rows.Next() {
		var q queued
		var p string
		if err := rows.Scan(&q.seq, &p); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(p), &q.msg) == nil {
			out = append(out, q)
		}
	}
	return out, rows.Err()
}

func (s *state) dequeue(seq int64) error {
	_, err := s.db.Exec(`DELETE FROM outbox WHERE seq = ?`, seq)
	return err
}

// dropWorkerQueue removes the queue this daemon kept before the gateway held
// every wait. A start still in it is reported as not started, so its caller
// does not wait for a worker that will never come.
func dropWorkerQueue(db *sql.DB) error {
	var has int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('worker_queue') WHERE name='id'`).Scan(&has); err != nil || has == 0 {
		return err
	}
	_, err := db.Exec(`INSERT OR IGNORE INTO start_outcome_outbox(key,kind,payload,ready,at)
		SELECT 'ns:'||id, ?, json_object('ref',id,'owner_session',owner,'project',project,'harness',harness,
			'reason','agent-net was upgraded while this start waited in the queue. Start it again'), 1, unixepoch() FROM worker_queue;
		DROP TABLE worker_queue`, outcomeNotStarted)
	return err
}

func (s *state) claudeResumeSource(key string) string {
	if s == nil || s.db == nil || key == "" {
		return ""
	}
	var src string
	if s.db.QueryRow(`SELECT source_native FROM claude_resume_sources WHERE session_key=?`, key).Scan(&src) != nil {
		return ""
	}
	return src
}

func (s *state) rememberClaudeResumeSource(key, source string) {
	if s == nil || s.db == nil || key == "" || source == "" {
		return
	}
	_, _ = s.db.Exec(`INSERT INTO claude_resume_sources(session_key,source_native) VALUES(?,?) ON CONFLICT(session_key) DO UPDATE SET source_native=excluded.source_native`, key, source)
}

func (s *state) forgetClaudeResumeSource(key string) {
	if s == nil || s.db == nil || key == "" {
		return
	}
	_, _ = s.db.Exec(`DELETE FROM claude_resume_sources WHERE session_key=?`, key)
}
