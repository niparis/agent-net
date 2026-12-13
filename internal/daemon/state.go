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

func openState(dir string) (*state, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "daemon.db")
	// Private from the start; SQLite gives -wal and -shm the mode of this file.
	if err := dbfile.Create(path); err != nil {
		return nil, err
	}
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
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
CREATE TABLE IF NOT EXISTS worker_delivery_risk (worker_id TEXT PRIMARY KEY, risk INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS worker_assessment_outbox (run_id TEXT PRIMARY KEY, payload TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS start_outcome_outbox (key TEXT PRIMARY KEY, kind TEXT NOT NULL, payload TEXT NOT NULL CHECK(json_valid(payload)), ready INTEGER NOT NULL DEFAULT 0, at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS worker_idle_notice (worker_id TEXT PRIMARY KEY, since INTEGER NOT NULL, notice_key TEXT NOT NULL, report TEXT NOT NULL DEFAULT '', sent INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS worker_no_restart (session_id TEXT PRIMARY KEY, why TEXT NOT NULL, at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS worker_lost_notice (worker_id TEXT PRIMARY KEY, run_generation INTEGER NOT NULL DEFAULT 0, sent INTEGER NOT NULL DEFAULT 0, wip_sha TEXT NOT NULL DEFAULT '', wip_sent INTEGER NOT NULL DEFAULT 0);
DROP TABLE IF EXISTS inventory_scan;
DROP TABLE IF EXISTS disk_alert;
DROP TABLE IF EXISTS cto_deliveries;
CREATE TABLE IF NOT EXISTS cto_proposal_carry (id INTEGER PRIMARY KEY, tool TEXT NOT NULL, action TEXT NOT NULL, args TEXT NOT NULL, reason TEXT NOT NULL, created_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS session_activity (harness TEXT NOT NULL, native_id TEXT NOT NULL, at INTEGER NOT NULL, PRIMARY KEY (harness, native_id));
CREATE TABLE IF NOT EXISTS session_announced (harness TEXT NOT NULL, native_id TEXT NOT NULL, at INTEGER NOT NULL, PRIMARY KEY (harness, native_id));
CREATE TABLE IF NOT EXISTS charter_sent (session_id TEXT PRIMARY KEY, hash TEXT NOT NULL, notes_hash TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS session_owner_stopped (harness TEXT NOT NULL, native_id TEXT NOT NULL, at_ms INTEGER NOT NULL, PRIMARY KEY (harness, native_id));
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
		err = carryOpenCTOProposals(db)
	}
	if err == nil {
		_, err = db.Exec(costSchema)
	}
	if err == nil {
		_, err = db.Exec(claudeDeliveriesSchema)
	}
	// A Claude message Claude Code holds for review is recorded on its
	// delivery row, so a daemon restart does not report it again and a later
	// release can be told from a first delivery. The frame columns describe
	// what Claude Code sees: its reply socket, the size and first line in a
	// hold notice, and the exact frame content a release writes back.
	for _, col := range []struct{ name, def string }{
		{"held_at", "INTEGER NOT NULL DEFAULT 0"},
		{"released_at", "INTEGER NOT NULL DEFAULT 0"},
		{"frame", "TEXT NOT NULL DEFAULT ''"},
		{"reply_sock", "TEXT NOT NULL DEFAULT ''"},
		{"preview", "TEXT NOT NULL DEFAULT ''"},
		{"frame_lines", "INTEGER NOT NULL DEFAULT 0"},
		{"frame_chars", "INTEGER NOT NULL DEFAULT 0"},
		{"frame_chars16", "INTEGER NOT NULL DEFAULT 0"},
		{"frame_hash", "TEXT NOT NULL DEFAULT ''"},
		{"held_entry", "TEXT NOT NULL DEFAULT ''"},
	} {
		var has int
		if err == nil {
			err = db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('claude_deliveries') WHERE name=?`, col.name).Scan(&has)
		}
		if err == nil && has == 0 {
			_, err = db.Exec(`ALTER TABLE claude_deliveries ADD COLUMN ` + col.name + ` ` + col.def)
		}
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
	var hasCleanupHarness int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('cleanup_worktrees') WHERE name='harness'`).Scan(&hasCleanupHarness); err != nil {
		db.Close()
		return nil, err
	}
	if hasCleanupHarness == 0 {
		if _, err := db.Exec(`ALTER TABLE cleanup_worktrees ADD COLUMN harness TEXT NOT NULL DEFAULT ''`); err != nil {
			db.Close()
			return nil, err
		}
	}
	for _, col := range []string{"retain_until", "dirty_logged_at", "retain_head", "held_until"} {
		var has int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('cleanup_worktrees') WHERE name=?`, col).Scan(&has); err != nil {
			db.Close()
			return nil, err
		}
		if has == 0 {
			spec := ` INTEGER NOT NULL DEFAULT 0`
			if col == "retain_head" {
				spec = ` TEXT NOT NULL DEFAULT ''`
			}
			if _, err := db.Exec(`ALTER TABLE cleanup_worktrees ADD COLUMN ` + col + spec); err != nil {
				db.Close()
				return nil, err
			}
		}
	}
	// A database from before the notes line shared the charter row gains the
	// column. An older row keeps "" and so has no notes hash yet.
	var hasNotesHash int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('charter_sent') WHERE name='notes_hash'`).Scan(&hasNotesHash); err != nil {
		db.Close()
		return nil, err
	}
	if hasNotesHash == 0 {
		if _, err := db.Exec(`ALTER TABLE charter_sent ADD COLUMN notes_hash TEXT NOT NULL DEFAULT ''`); err != nil {
			db.Close()
			return nil, err
		}
	}
	// harness_ref is what a harness needs to find its worker again: the
	// background session ID of a Claude worker, the address of a Codex one.
	// A table from an older version does not have it.
	var hasRef int
	db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('workers') WHERE name = 'harness_ref'`).Scan(&hasRef)
	if hasRef == 0 {
		if _, err := db.Exec(`ALTER TABLE workers ADD COLUMN harness_ref TEXT NOT NULL DEFAULT ''`); err != nil {
			db.Close()
			return nil, err
		}
	}
	// state is the delivery record of a message (decision 0053). A table
	// from an older version has only delivered messages in it, so the
	// default keeps those rows delivered.
	var hasDeliveryState int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('delivered') WHERE name = 'state'`).Scan(&hasDeliveryState); err != nil {
		db.Close()
		return nil, err
	}
	if hasDeliveryState == 0 {
		if _, err := db.Exec(`ALTER TABLE delivered ADD COLUMN state TEXT NOT NULL DEFAULT 'delivered'`); err != nil {
			db.Close()
			return nil, err
		}
	}
	// task_text is the short task line shown for a worker. resumable is 1 for
	// a worker that ended after its hand-back and whose harness session is
	// kept, so a message from its owner can start it again. reported says the
	// gateway has been told that it ended. A table from an older version does
	// not have these columns.
	for _, col := range []struct{ name, spec string }{
		{"run_generation", `run_generation INTEGER NOT NULL DEFAULT 0`},
		{"task_text", `task_text TEXT NOT NULL DEFAULT ''`},
		{"failure", `failure TEXT NOT NULL DEFAULT ''`},
		{"title", `title TEXT NOT NULL DEFAULT ''`},
		{"resumable", `resumable INTEGER NOT NULL DEFAULT 0`},
		{"reported", `reported INTEGER NOT NULL DEFAULT 0`},
		{"task_full", `task_full TEXT NOT NULL DEFAULT ''`},
		{"permissions", `permissions TEXT NOT NULL DEFAULT ''`},
		{"done_partial", `done_partial INTEGER NOT NULL DEFAULT 0`},
		{"continue_count", `continue_count INTEGER NOT NULL DEFAULT 0`},
		{"fix_count", `fix_count INTEGER NOT NULL DEFAULT 0`},
		{"continue_run", `continue_run INTEGER NOT NULL DEFAULT 0`},
		{"fix_run", `fix_run INTEGER NOT NULL DEFAULT 0`},
		{"pending_handback", `pending_handback INTEGER NOT NULL DEFAULT 0`},
		{"pending_partial", `pending_partial INTEGER NOT NULL DEFAULT 0`},
		{"difficulty_asked", `difficulty_asked TEXT NOT NULL DEFAULT ''`},
		{"difficulty_used", `difficulty_used TEXT NOT NULL DEFAULT ''`},
		{"touches", `touches TEXT NOT NULL DEFAULT ''`},
		{"auto_continue", `auto_continue INTEGER NOT NULL DEFAULT 1`},
		{"auto_continue_count", `auto_continue_count INTEGER NOT NULL DEFAULT 0`},
		{"auto_continue_run", `auto_continue_run INTEGER NOT NULL DEFAULT 0`},
		{"task_id", `task_id TEXT NOT NULL DEFAULT ''`},
		{"midrun_count", `midrun_count INTEGER NOT NULL DEFAULT 0`},
		{"midrun_run", `midrun_run INTEGER NOT NULL DEFAULT 0`},
		{"notice_since_request", `notice_since_request INTEGER NOT NULL DEFAULT 0`},
		{"change_id", `change_id TEXT NOT NULL DEFAULT ''`},
		{"fixes", `fixes TEXT NOT NULL DEFAULT ''`},
		{"run_evidence", `run_evidence TEXT NOT NULL DEFAULT 'null'`},
	} {
		var has int
		db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('workers') WHERE name = ?`, col.name).Scan(&has)
		if has == 0 {
			if _, err := db.Exec(`ALTER TABLE workers ADD COLUMN ` + col.spec); err != nil {
				db.Close()
				return nil, err
			}
		}
	}
	var hasMidrunSeen int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('workers') WHERE name='midrun_seen'`).Scan(&hasMidrunSeen); err != nil {
		db.Close()
		return nil, err
	}
	if hasMidrunSeen == 0 {
		if _, err := db.Exec(`ALTER TABLE workers ADD COLUMN midrun_seen INTEGER NOT NULL DEFAULT 0`); err != nil {
			db.Close()
			return nil, err
		}
		if _, err := db.Exec(`UPDATE workers SET midrun_seen=1 WHERE task_msg<>''`); err != nil {
			db.Close()
			return nil, err
		}
	}
	var hasWorkerOwnerName int
	db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('workers') WHERE name = 'owner_name'`).Scan(&hasWorkerOwnerName)
	if hasWorkerOwnerName == 0 {
		if _, err := db.Exec(`ALTER TABLE workers ADD COLUMN owner_name TEXT NOT NULL DEFAULT ''`); err != nil {
			db.Close()
			return nil, err
		}
	}
	var hasCTOGraphAfter int
	db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('cto') WHERE name = 'graph_after'`).Scan(&hasCTOGraphAfter)
	if hasCTOGraphAfter == 0 {
		if _, err := db.Exec(`ALTER TABLE cto ADD COLUMN graph_after INTEGER NOT NULL DEFAULT 0`); err != nil {
			db.Close()
			return nil, err
		}
	}
	for _, col := range []struct{ table, name, spec string }{
		{"cto", "claude_session_id", "claude_session_id TEXT NOT NULL DEFAULT ''"},
		{"cto", "claude_graph_after", "claude_graph_after INTEGER NOT NULL DEFAULT 0"},
		{"cto", "active_harness", "active_harness TEXT NOT NULL DEFAULT 'opencode'"},
		{"cto", "opencode_model", "opencode_model TEXT NOT NULL DEFAULT ''"},
		{"cto", "claude_model", "claude_model TEXT NOT NULL DEFAULT ''"},
		{"cto", "models_migrated", "models_migrated INTEGER NOT NULL DEFAULT 0"},
		{"cto", "models", "models TEXT NOT NULL DEFAULT ''"},
		{"cto", "active_model", "active_model TEXT NOT NULL DEFAULT ''"},
		{"cto", "conversations_migrated", "conversations_migrated INTEGER NOT NULL DEFAULT 0"},
		{"cto", "setup_skill_hash", "setup_skill_hash TEXT NOT NULL DEFAULT ''"},
		{"cto", "setup_skill_listed", "setup_skill_listed INTEGER NOT NULL DEFAULT 0"},
		{"cto", "codex_model", "codex_model TEXT NOT NULL DEFAULT ''"},
		{"cto", "stopped_by_owner", "stopped_by_owner INTEGER NOT NULL DEFAULT 0"},
		{"cto", "running_at_stop", "running_at_stop TEXT NOT NULL DEFAULT ''"},
		{"cto_actions", "harness", "harness TEXT NOT NULL DEFAULT 'opencode'"},
	} {
		var has int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, col.table, col.name).Scan(&has); err != nil {
			db.Close()
			return nil, err
		}
		if has == 0 {
			if _, err := db.Exec(`ALTER TABLE ` + col.table + ` ADD COLUMN ` + col.spec); err != nil {
				db.Close()
				return nil, err
			}
		}
	}
	var hasOpenCodeLastModel int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('cto') WHERE name = 'opencode_last_model'`).Scan(&hasOpenCodeLastModel); err != nil {
		db.Close()
		return nil, err
	}
	if hasOpenCodeLastModel == 0 {
		if _, err := db.Exec(`ALTER TABLE cto ADD COLUMN opencode_last_model TEXT NOT NULL DEFAULT ''`); err != nil {
			db.Close()
			return nil, err
		}
		// Before per-harness model settings, opencode_model remembered the
		// model last applied to the live OpenCode conversation.
		if _, err := db.Exec(`UPDATE cto SET opencode_last_model=opencode_model`); err != nil {
			db.Close()
			return nil, err
		}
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
	if _, err := db.Exec(agyStartsSchema); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(agyTypedSchema); err != nil {
		db.Close()
		return nil, err
	}
	for _, col := range agyMainsColumns {
		var has int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('agy_main_sessions') WHERE name = ?`, col.name).Scan(&has); err != nil {
			db.Close()
			return nil, err
		}
		if has == 0 {
			if _, err := db.Exec(`ALTER TABLE agy_main_sessions ADD COLUMN ` + col.spec); err != nil {
				db.Close()
				return nil, err
			}
		}
	}
	// Fix files that an older version made with the default mode.
	if err := dbfile.Secure(path); err != nil {
		db.Close()
		return nil, err
	}
	return &state{db: db}, nil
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
	rows, err := s.db.Query(`SELECT native,restarted_at,posted_at FROM mcp_repair`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*mcpRepairState{}
	for rows.Next() {
		var native string
		var restarted, posted int64
		if err := rows.Scan(&native, &restarted, &posted); err != nil {
			return nil, err
		}
		repair := &mcpRepairState{}
		if restarted > 0 {
			repair.restartedAt = time.Unix(restarted, 0)
		}
		if posted > 0 {
			repair.posted = true
		}
		out[native] = repair
	}
	return out, rows.Err()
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
	rows, err := s.db.Query(`SELECT harness, native_id, at FROM session_activity`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var harness, native string
		var at int64
		if err := rows.Scan(&harness, &native, &at); err != nil {
			return nil, err
		}
		out[key(harness, native)] = time.Unix(0, at)
	}
	return out, rows.Err()
}

// sessionAnnounced loads which sessions have announced a task, keyed by
// harness and native ID. It survives a daemon restart: a session that
// announced must not get the reminder again.
func (s *state) sessionAnnounced() (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT harness, native_id FROM session_announced`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var harness, native string
		if err := rows.Scan(&harness, &native); err != nil {
			return nil, err
		}
		out[key(harness, native)] = true
	}
	return out, rows.Err()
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
	rows, err := s.db.Query(`SELECT session_id, hash, notes_hash FROM charter_sent`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]charterSent{}
	for rows.Next() {
		var sid string
		var sent charterSent
		if err := rows.Scan(&sid, &sent.charter, &sent.notes); err != nil {
			return nil, err
		}
		out[sid] = sent
	}
	return out, rows.Err()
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

// ownerStoppedAt is when the owner stopped the session, or false for a session
// the owner did not stop (or used again since).
func (s *state) ownerStoppedAt(harness, native string) (int64, bool, error) {
	var at int64
	err := s.db.QueryRow(`SELECT at_ms FROM session_owner_stopped WHERE harness=? AND native_id=?`, harness, native).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return at, err == nil, err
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
