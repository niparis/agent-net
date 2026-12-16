package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/niparis/agent-net/internal/dbfile"
	"github.com/niparis/agent-net/internal/delivery"
	"github.com/niparis/agent-net/internal/org"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/sessions"
	"github.com/niparis/agent-net/internal/sqlitecache"
	"github.com/niparis/agent-net/internal/temppath"
	"github.com/niparis/agent-net/internal/workers"
	_ "modernc.org/sqlite"
)

// Rejection is an error caused by the caller breaking a rule, not by a fault.
type Rejection string

func (r Rejection) Error() string { return string(r) }

func reject(format string, args ...any) error { return Rejection(fmt.Sprintf(format, args...)) }

// Store is the gateway's SQLite database.
type Store struct {
	graphRefsOn    atomic.Bool
	settingsHookMu sync.RWMutex
	settingsHook   func()
	charterHookMu  sync.RWMutex
	charterHook    func()
	// stateTopicBumps counts the writes of gateway_state values that a screen
	// shows, one counter per topic (see bumpStateTopics).
	stateTopicBumps sync.Map
	// picker is a test hook: a table set here is read before the worker
	// store's own cache (paused_model_test.go).
	picker pickerState

	checkMu         sync.Mutex
	pendingMu       sync.Mutex
	pendingEpisodes map[string]pendingEpisode
	pendingStalls   int
	leadOutMu       sync.Mutex
	leadOut         []protocol.Message
	// linkMu makes the link down and up writes of a machine take turns, so a
	// late drop cannot read an old last frame and then write itself on top of
	// the return that already cleared the outage.
	linkMu sync.Mutex
	db     *storeDB
	// deliveryOnce makes the delivery store once; deliveryStore holds it.
	deliveryOnce  sync.Once
	deliveryStore *delivery.Store
	// bindingLast is the binding stamp (bindingTables) seen at the last check
	// (bindingWrote). It only goes up, under bindingMu.
	bindingMu   sync.Mutex
	bindingLast uint64
	// orgOnce makes the org store once; orgStore holds it.
	orgOnce  sync.Once
	orgStore *org.Store
	// workersOnce makes the worker store once; workersStore holds it.
	workersOnce  sync.Once
	workersStore *workers.Store
	// sessionsOnce makes the session lifecycle store once; sessionsStore holds it.
	sessionsOnce  sync.Once
	sessionsStore *sessions.Store
	// connector opens the database connection. Its write count says when
	// data read from the database may be out of date.
	connector *sqlitecache.Connector
	// convEpoch makes the conversations list version unique to this store. The
	// write counter below it starts from zero in every process, so without it
	// a restarted gateway would hand out a version another process already
	// used.
	convEpoch uint32
	// rc keeps reads that stay current until the next write. See readThrough.
	rc readCache
	// tempFolders lists folders whose sessions belong to no project. Nil
	// uses the system temporary folders; an empty list turns the rule off.
	tempFolders []string
	now         func() time.Time
	// logf writes a structured log line; the gateway sets it. Never pass a
	// message body to it.
	logf func(event string, kv ...any)
	// machineFacts are the live machine facts a test step task shows, read
	// from the daemon's usage report. The gateway sets it; nil in a Store
	// with no gateway.
	machineFacts func(c protocol.Change, session string) string

	// path is the gateway.db file, for the size before and after a vacuum.
	path string
	// ckpt checkpoints the write-ahead log (checkpoint.go). Nil for a store
	// that only reads.
	ckpt *checkpointer
	// vacuumMu guards the weekly schedule of the vacuum.
	vacuumMu   sync.Mutex
	lastVacuum time.Time

	// bucketMu guards buckets. It is a leaf lock: nothing waits for the
	// database while it is held, so allow can run inside a message
	// transaction without a lock-order cycle with the writer.
	bucketMu sync.Mutex
	buckets  map[string]*bucket
	learnMu  sync.Mutex
	// hiddenMu serializes reads that prune expired session entries with writes.
	hiddenMu sync.Mutex

	// repoFolded is set once migrate has run, so the repo columns exist.
	// Readers that run later use the columns without asking the schema.
	repoFolded atomic.Bool

	// ownerWords holds what the owner typed, in memory only (owner_words.go).
	ownerWords ownerWords
}

type bucket struct {
	tokens float64
	last   time.Time
}

// tempRoots is the list of folders that hold no project. Nil means the system
// temporary folders; an empty list turns the rule off (tests).
func (s *Store) tempRoots() []string {
	if s.tempFolders != nil {
		return s.tempFolders
	}
	return temppath.Default()
}

// baselineSchemaVersion is the schema version that schema.sql makes. v0.6
// squashed migrations 1 to 261, the history up to v0.5.185, into that one file
// (decision 0202).
const baselineSchemaVersion = 261

// baselineRelease is the last release that can upgrade a file older than the
// baseline. The error that refuses such a file names it.
const baselineRelease = "v0.5.185"

// baselineSchema makes an empty file a version 261 store in one step.
//
//go:embed schema.sql
var baselineSchema string

// migrations are applied in order after the baseline: migrations[0] makes
// version 262. Never edit one that has shipped; testdata/migrations.lock holds
// one hash per migration, after the 261 lines of the squashed history.
var migrations = []string{
	// 262: when the machine of an offline lead session found its folder gone.
	`ALTER TABLE sessions ADD COLUMN folder_gone_at INTEGER NOT NULL DEFAULT 0`,
	// 263: drops the nudge pause and firing tables. The chief's pause tools
	// and the nudge log are gone, so nothing reads or writes them.
	`DROP INDEX IF EXISTS nudge_sessions_limited;
DROP INDEX IF EXISTS nudge_repo_sessions_limited;
DROP TABLE IF EXISTS nudge_fires;
DROP TABLE IF EXISTS nudge_pauses`,
	// 264: finds the stored owner ask of a delivery step by its key alone, on
	// every gateway start, without scanning the messages.
	`CREATE INDEX messages_step_ask ON messages (idem_key) WHERE idem_key GLOB 'owner_item:step:*'`,
	// 265: drops the playbook and the write-only worker ratings. Nothing reads
	// them.
	`DROP TABLE IF EXISTS playbook;
DROP TABLE IF EXISTS worker_ratings`,
	// 266: what the session's daemon warns its owner about.
	`ALTER TABLE sessions ADD COLUMN warning TEXT NOT NULL DEFAULT ''`,
	// 267: starts wait for room across all registered machines.
	`CREATE TABLE gateway_worker_queue (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, caller TEXT NOT NULL, owner TEXT NOT NULL,
 request TEXT NOT NULL, created_at INTEGER NOT NULL
)`,
	// 268: what an automatic start asked for, so it can move to another model.
	`ALTER TABLE worker_starts ADD COLUMN request TEXT NOT NULL DEFAULT ''`,
	// 269: the suites that agent-net test-run finished, tied to a change.
	`CREATE TABLE delivery_test_runs (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE,
 change_id TEXT NOT NULL,
 revision INTEGER NOT NULL,
 session TEXT NOT NULL,
 command TEXT NOT NULL,
 cwd TEXT NOT NULL DEFAULT '',
 head_commit TEXT NOT NULL DEFAULT '',
 exit_code INTEGER NOT NULL,
 duration_ms INTEGER NOT NULL,
 started_at INTEGER NOT NULL,
 at INTEGER NOT NULL
);
CREATE INDEX delivery_test_runs_change ON delivery_test_runs(change_id, revision, seq);
CREATE INDEX delivery_test_runs_head ON delivery_test_runs(head_commit, exit_code)`,
	// 270: Teams are gone; the three-level pyramid covers them (decision 0205).
	// The bot triggers are made again because they named agents.team_id.
	`DROP TRIGGER team_owner_delete;
DROP TRIGGER team_owner_tombstone;
DROP TRIGGER bot_agent_revoke;
DROP TRIGGER bot_names_revoke;
CREATE TRIGGER bot_agent_revoke AFTER UPDATE OF revoked_at ON apps WHEN NEW.kind='bot' AND OLD.revoked_at IS NULL AND NEW.revoked_at IS NOT NULL BEGIN
 UPDATE agents SET tombstone=CASE WHEN role='bot' THEN 1 ELSE tombstone END, updated_at=CASE WHEN role='bot' THEN NEW.revoked_at ELSE updated_at END WHERE id=NEW.id;
END;
CREATE TRIGGER bot_names_revoke AFTER UPDATE OF revoked_at ON apps WHEN NEW.kind='bot' AND OLD.revoked_at IS NULL AND NEW.revoked_at IS NOT NULL BEGIN
 UPDATE agents SET tombstone=1, updated_at=NEW.revoked_at WHERE role='bot' AND substr(id,1,length(NEW.id)+1)=NEW.id||'/';
END;
-- Team rows go down to the repos of each active team before they are deleted,
-- so the repos keep what the team gave them. Rules and refuses join across
-- levels, so the team's text goes in front of a repo's own text.
INSERT INTO charter_values(level,scope,attr,value,updated_at,updated_by)
 SELECT 'repo',r.id,v.attr,v.value,v.updated_at,v.updated_by
 FROM charter_values v JOIN teams t ON t.id=v.scope AND t.active=1 JOIN repos r ON r.team_id=t.id
 WHERE v.level='team' AND v.attr IN ('rules','refuses') AND v.value<>''
 ON CONFLICT(level,scope,attr) DO UPDATE SET value=CASE WHEN charter_values.value='' THEN excluded.value ELSE excluded.value||'; '||charter_values.value END,updated_at=excluded.updated_at,updated_by=excluded.updated_by;
-- Any other attribute is replaced at its own level, so a repo's own value wins.
INSERT INTO charter_values(level,scope,attr,value,updated_at,updated_by)
 SELECT 'repo',r.id,v.attr,v.value,v.updated_at,v.updated_by
 FROM charter_values v JOIN teams t ON t.id=v.scope AND t.active=1 JOIN repos r ON r.team_id=t.id
 WHERE v.level='team' AND v.attr NOT IN ('rules','refuses') AND v.value<>''
 ON CONFLICT(level,scope,attr) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at,updated_by=excluded.updated_by WHERE charter_values.value='';
-- The team's own purpose is the purpose of each repo that has none. It runs after
-- the team's charter, so a purpose the team set in the charter wins.
INSERT INTO charter_values(level,scope,attr,value,updated_at,updated_by)
 SELECT 'repo',r.id,'purpose',t.purpose,t.updated_at,'teams_removed'
 FROM teams t JOIN repos r ON r.team_id=t.id
 WHERE t.active=1 AND t.purpose<>''
 ON CONFLICT(level,scope,attr) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at,updated_by=excluded.updated_by WHERE charter_values.value='';
-- An Agent of an active team that leads no repo has no repo to take the team's
-- rows, so they go down to its own level. Its own value still wins.
INSERT INTO charter_values(level,scope,attr,value,updated_at,updated_by)
 SELECT 'agent',a.id,v.attr,v.value,v.updated_at,v.updated_by
 FROM charter_values v JOIN teams t ON t.id=v.scope AND t.active=1 JOIN agents a ON a.team_id=t.id
 WHERE v.level='team' AND v.attr IN ('rules','refuses') AND v.value<>''
 AND NOT EXISTS(SELECT 1 FROM repos r WHERE r.lead_agent_id=a.id)
 ON CONFLICT(level,scope,attr) DO UPDATE SET value=CASE WHEN charter_values.value='' THEN excluded.value ELSE excluded.value||'; '||charter_values.value END,updated_at=excluded.updated_at,updated_by=excluded.updated_by;
INSERT INTO charter_values(level,scope,attr,value,updated_at,updated_by)
 SELECT 'agent',a.id,v.attr,v.value,v.updated_at,v.updated_by
 FROM charter_values v JOIN teams t ON t.id=v.scope AND t.active=1 JOIN agents a ON a.team_id=t.id
 WHERE v.level='team' AND v.attr NOT IN ('rules','refuses') AND v.value<>''
 AND NOT EXISTS(SELECT 1 FROM repos r WHERE r.lead_agent_id=a.id)
 ON CONFLICT(level,scope,attr) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at,updated_by=excluded.updated_by WHERE charter_values.value='';
INSERT INTO charter_values(level,scope,attr,value,updated_at,updated_by)
 SELECT 'agent',a.id,'purpose',t.purpose,t.updated_at,'teams_removed'
 FROM teams t JOIN agents a ON a.team_id=t.id
 WHERE t.active=1 AND t.purpose<>''
 AND NOT EXISTS(SELECT 1 FROM repos r WHERE r.lead_agent_id=a.id)
 ON CONFLICT(level,scope,attr) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at,updated_by=excluded.updated_by WHERE charter_values.value='';
-- A repo keeps its own setting and skill entry for a key or name; the team's fill the rest.
INSERT INTO setting_values(key,level,scope,item,value,revision)
 SELECT v.key,'repo',r.id,v.item,v.value,v.revision
 FROM setting_values v JOIN teams t ON t.id=v.scope AND t.active=1 JOIN repos r ON r.team_id=t.id
 WHERE v.level='team'
 ON CONFLICT(key,level,scope,item) DO NOTHING;
INSERT INTO skill_node_lists(level,scope,name,action,pin,added_by,added_at)
 SELECT 'repo',r.id,v.name,v.action,v.pin,v.added_by,v.added_at
 FROM skill_node_lists v JOIN teams t ON t.id=v.scope AND t.active=1 JOIN repos r ON r.team_id=t.id
 WHERE v.level='team'
 ON CONFLICT(level,scope,name) DO NOTHING;
-- The same settings and skill entries go to an Agent of an active team that
-- leads no repo.
INSERT INTO setting_values(key,level,scope,item,value,revision)
 SELECT v.key,'agent',a.id,v.item,v.value,v.revision
 FROM setting_values v JOIN teams t ON t.id=v.scope AND t.active=1 JOIN agents a ON a.team_id=t.id
 WHERE v.level='team'
 AND NOT EXISTS(SELECT 1 FROM repos r WHERE r.lead_agent_id=a.id)
 ON CONFLICT(key,level,scope,item) DO NOTHING;
INSERT INTO skill_node_lists(level,scope,name,action,pin,added_by,added_at)
 SELECT 'agent',a.id,v.name,v.action,v.pin,v.added_by,v.added_at
 FROM skill_node_lists v JOIN teams t ON t.id=v.scope AND t.active=1 JOIN agents a ON a.team_id=t.id
 WHERE v.level='team'
 AND NOT EXISTS(SELECT 1 FROM repos r WHERE r.lead_agent_id=a.id)
 ON CONFLICT(level,scope,name) DO NOTHING;
-- A team scope covered the repos of the team and the repos its agents lead. Each
-- of those repos gets the same scope, and a repo scope it already has keeps its note.
INSERT INTO node_scopes(node,kind,over_ref,note,set_by,set_at)
 SELECT ns.node,ns.kind,'repo:'||r.id,ns.note,ns.set_by,ns.set_at
 FROM node_scopes ns JOIN repos r ON r.team_id=substr(ns.over_ref,6) OR r.lead_agent_id IN (SELECT a.id FROM agents a WHERE a.team_id=substr(ns.over_ref,6))
 WHERE ns.over_ref GLOB 'team:?*'
 ON CONFLICT(node,kind,over_ref) DO NOTHING;
-- A rule scoped to a team applied in the repos of that team. Each live one
-- becomes one repo rule per repo with the same words, kind, scope, tags, pin
-- and source, and the team-scoped original is voided so it applies once. The
-- inserts keep standing_orders_fts in step; its triggers do that work.
INSERT INTO standing_orders(id,text,saved_at,source,tags,pinned,updated_at,kind,area,ref,scope,scope_ref,description,used_at,uses,action,category)
 SELECT o.id||'/repo/'||r.id,o.text,o.saved_at,o.source,o.tags,o.pinned,o.updated_at,o.kind,'repo:'||r.id,o.ref,o.scope,o.scope_ref,o.description,o.used_at,o.uses,o.action,o.category
 FROM standing_orders o JOIN teams t ON t.id=substr(o.area,6) JOIN repos r ON r.team_id=t.id
 WHERE o.area GLOB 'team:?*' AND o.voided_at=0
 ON CONFLICT(id) DO NOTHING;
UPDATE standing_orders SET voided_at=unixepoch(),void_reason='teams removed: copied to repo areas'
 WHERE voided_at=0 AND area GLOB 'team:?*'
 AND EXISTS(SELECT 1 FROM teams t JOIN repos r ON r.team_id=t.id WHERE t.id=substr(standing_orders.area,6));
-- A team rule whose team is gone still holds where the team name is a repo.
-- One that names nothing keeps its area and stays live for the lead to decide.
UPDATE standing_orders SET area='repo:'||substr(area,6)
 WHERE voided_at=0 AND area GLOB 'team:?*'
 AND NOT EXISTS(SELECT 1 FROM teams WHERE id=substr(standing_orders.area,6))
 AND EXISTS(SELECT 1 FROM repos WHERE id=substr(standing_orders.area,6));
DELETE FROM charter_values WHERE level='team';
DELETE FROM setting_values WHERE level='team';
DELETE FROM skill_node_lists WHERE level='team';
DELETE FROM node_scopes WHERE over_ref GLOB 'team:*';
DROP INDEX agents_team;
DROP INDEX repos_team;
ALTER TABLE agents DROP COLUMN team_id;
ALTER TABLE repos DROP COLUMN team_id;
ALTER TABLE repos DROP COLUMN held_back;
DROP TABLE teams`,
	// 271: the minute stall check reads only live sessions instead of every
	// session the file ever held, and finds the open changes of a caller and
	// the online workers of a session without scanning those tables. The
	// notice sweep runs on every session report, so its nudge carrier lookup
	// reads only nudge messages instead of every stored message in the file.
	`CREATE INDEX sessions_stall_scan ON sessions (harness) WHERE online=1 AND worker='' AND waiting='';
CREATE INDEX sessions_online_workers ON sessions (online) WHERE online=1 AND worker<>'';
CREATE INDEX delivery_changes_caller ON delivery_changes (caller, state, revision);
CREATE INDEX messages_agent_net_pending ON messages (sender, idem_key) WHERE sender='agent-net' AND state IN ('stored','dispatched')`,
	// 272: each step dispatch looks for requests still due a reminder. Without
	// this index it read every open message of any type to find them.
	`CREATE INDEX messages_requests_due ON messages (state, created_at) WHERE type='request'`,
	// 273: removes the owner's standing orders and rules. They live in
	// charters now and no code reads them. Notes, answers and the table stay.
	// The delete trigger copies each removed row into the history table, so
	// the order rows are purged from it after.
	`DELETE FROM standing_orders WHERE kind IN ('order','rule');
DELETE FROM standing_order_history WHERE kind IN ('order','rule')`,
	// 274: drops the gateway's skill store. Skills are the machine's own now:
	// a session reads its home skill folders and its repo's, and nothing scans
	// or archives them (owner's answer of 2026-12-12).
	`DROP INDEX IF EXISTS skill_archive_content;
DROP INDEX IF EXISTS skill_archive_live;
DROP INDEX IF EXISTS skill_archive_in_use;
DROP INDEX IF EXISTS skill_node_lists_node;
DROP TABLE IF EXISTS skill_archive;
DROP TABLE IF EXISTS skill_archive_blocks;
DROP TABLE IF EXISTS skill_changes;
DROP TABLE IF EXISTS skill_node_lists`,
	// 275: the reserved sender agent-net is never a worker. A worker brief sent
	// to it used to set worker_side to agent-net, so the thread list showed a
	// worker thread for the system. The five triggers that set worker_side skip
	// the system, and each row that carries it is set again: a worker on the
	// other side keeps the row, and any other row is cleared.
	`DROP TRIGGER messages_thread_ai;
DROP TRIGGER messages_thread_au;
DROP TRIGGER sessions_worker_ai;
DROP TRIGGER sessions_worker_au;
DROP TRIGGER sessions_worker_ad;
CREATE TRIGGER messages_thread_ai AFTER INSERT ON messages BEGIN
 UPDATE messages SET pair_gid = CASE
 WHEN sender = 'agent-net' OR recipient = 'agent-net' THEN conversation_id
 WHEN sender < recipient THEN 'pair:' || sender || char(0) || recipient
 ELSE 'pair:' || recipient || char(0) || sender END, worker_lifecycle = CASE WHEN body LIKE '[agent-net worker notice]%' AND (
 instr(body, char(10)||'status: started'||char(10)) > 0 OR
 instr(body, char(10)||'status: difficulty'||char(10)) > 0 OR
 instr(body, char(10)||'status: queued'||char(10)) > 0 OR
 instr(body, char(10)||'status: not started'||char(10)) > 0) THEN 1 ELSE 0 END, blocked = CASE WHEN body LIKE '%blocked on%' OR body LIKE '%blocked by%'
 OR body LIKE '%blocked:%' OR body LIKE '%is blocked%' OR body LIKE '%I am blocked%'
 THEN 1 ELSE 0 END, worker_side = CASE WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender AND s.worker <> '')
			OR (messages.sender <> 'agent-net' AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.sender
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.sender
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.sender
		WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient AND s.worker <> '')
			OR (messages.recipient <> 'agent-net' AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.recipient
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.recipient
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.recipient ELSE '' END WHERE rowid = new.rowid;
END;
CREATE TRIGGER messages_thread_au AFTER UPDATE OF body ON messages BEGIN
 UPDATE messages SET pair_gid = CASE
 WHEN sender = 'agent-net' OR recipient = 'agent-net' THEN conversation_id
 WHEN sender < recipient THEN 'pair:' || sender || char(0) || recipient
 ELSE 'pair:' || recipient || char(0) || sender END, worker_lifecycle = CASE WHEN body LIKE '[agent-net worker notice]%' AND (
 instr(body, char(10)||'status: started'||char(10)) > 0 OR
 instr(body, char(10)||'status: difficulty'||char(10)) > 0 OR
 instr(body, char(10)||'status: queued'||char(10)) > 0 OR
 instr(body, char(10)||'status: not started'||char(10)) > 0) THEN 1 ELSE 0 END, blocked = CASE WHEN body LIKE '%blocked on%' OR body LIKE '%blocked by%'
 OR body LIKE '%blocked:%' OR body LIKE '%is blocked%' OR body LIKE '%I am blocked%'
 THEN 1 ELSE 0 END, worker_side = CASE WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender AND s.worker <> '')
			OR (messages.sender <> 'agent-net' AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.sender
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.sender
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.sender
		WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient AND s.worker <> '')
			OR (messages.recipient <> 'agent-net' AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.recipient
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.recipient
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.recipient ELSE '' END WHERE rowid = new.rowid;
END;
CREATE TRIGGER sessions_worker_ai AFTER INSERT ON sessions WHEN new.worker <> '' BEGIN
 UPDATE messages SET worker_side = CASE WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender AND s.worker <> '')
			OR (messages.sender <> 'agent-net' AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.sender
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.sender
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.sender
		WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient AND s.worker <> '')
			OR (messages.recipient <> 'agent-net' AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.recipient
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.recipient
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.recipient ELSE '' END WHERE sender = new.id OR recipient = new.id;
END;
CREATE TRIGGER sessions_worker_au AFTER UPDATE OF worker ON sessions WHEN old.worker <> new.worker BEGIN
 UPDATE messages SET worker_side = CASE WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender AND s.worker <> '')
			OR (messages.sender <> 'agent-net' AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.sender
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.sender
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.sender
		WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient AND s.worker <> '')
			OR (messages.recipient <> 'agent-net' AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.recipient
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.recipient
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.recipient ELSE '' END WHERE sender = new.id OR recipient = new.id;
END;
CREATE TRIGGER sessions_worker_ad AFTER DELETE ON sessions WHEN old.worker <> '' BEGIN
 UPDATE messages SET worker_side = CASE WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender AND s.worker <> '')
			OR (messages.sender <> 'agent-net' AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.sender
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.sender
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.sender
		WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient AND s.worker <> '')
			OR (messages.recipient <> 'agent-net' AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.recipient
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.recipient
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.recipient ELSE '' END WHERE sender = old.id OR recipient = old.id;
END;
 UPDATE messages SET worker_side = CASE WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender AND s.worker <> '')
			OR (messages.sender <> 'agent-net' AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.sender
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.sender
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.sender
		WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient AND s.worker <> '')
			OR (messages.recipient <> 'agent-net' AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.recipient
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.recipient
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.recipient ELSE '' END WHERE worker_side = 'agent-net';
`,
	// 276: find batch members without assuming that recipients match.
	`CREATE INDEX messages_batch_id ON messages(batch_id) WHERE batch_id<>''`,
	// 277: the chief of staff is gone (decision 0222). What went to it goes to
	// the CTO. Its session stays, as an ordinary session.
	`DELETE FROM gateway_state WHERE key IN ('chief_session','chief_cleared');
DELETE FROM setting_values WHERE key IN ('chief.model','chief.brief_time')`,
	// Remove the retired request prompt stamp and its pending session text.
	`DROP INDEX IF EXISTS messages_owner_prompt;
ALTER TABLE messages DROP COLUMN owner_prompt;
ALTER TABLE sessions DROP COLUMN owner_prompt;
ALTER TABLE sessions DROP COLUMN owner_prompt_at`,
	// Machine settings share the existing value store.
	`CREATE TABLE setting_values_new (
 key TEXT NOT NULL, level TEXT NOT NULL CHECK (level IN ('network', 'team', 'repo', 'agent', 'machine')),
 scope TEXT NOT NULL, item TEXT NOT NULL DEFAULT '', value TEXT NOT NULL CHECK (json_valid(value)),
 revision INTEGER NOT NULL, PRIMARY KEY (key, level, scope, item),
 CHECK (level <> 'network' OR scope = 'network'));
INSERT INTO setting_values_new(key,level,scope,item,value,revision)
 SELECT key,level,scope,item,value,revision FROM setting_values;
DROP TABLE setting_values;
ALTER TABLE setting_values_new RENAME TO setting_values`,
	// 280: drops every table and column that no code reads or writes any more
	// after the deletion waves of v0.6.52 to v0.6.78, then the open VACUUMs
	// once (vacuumAfterVersion). Kept on purpose: messages.worker_side,
	// worker_lifecycle and pair_gid, which the thread triggers still keep in
	// step, and graph_outcomes.reply_id, a primary key column of a table the
	// owner-words gate reads (SQLite cannot drop it).
	// Also deleted: the settings_network_token row of the dropped token columns.
	// The settings revision lived in setting_history before gateway_state held
	// it. The row is seeded from the old maximum, and the merger_removed
	// trigger bumps the gateway_state row, because it wrote the table.
	`INSERT OR IGNORE INTO gateway_state(key,value,updated_at)
 SELECT 'settings_revision', CAST(COALESCE(MAX(revision),0) AS TEXT), 0 FROM setting_history;
DROP TRIGGER merger_removed;
CREATE TRIGGER merger_removed AFTER UPDATE OF merger_session ON repos
WHEN OLD.merger_session<>'' AND NEW.merger_session='' BEGIN
UPDATE messages SET state='expired' WHERE state IN ('stored','dispatched','failed') AND id IN (
SELECT d.value FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id JOIN json_each(t.notices) d
WHERE t.owner_node='/merger' AND c.project=OLD.id);
UPDATE delivery_step_tasks SET notices='{}',owner_node='/caller',claimed_by='',urgent=1
WHERE owner_node='/merger' AND change_id IN (SELECT c.id FROM delivery_changes c WHERE c.project=OLD.id);
INSERT OR IGNORE INTO graph_edges(source,target,kind,mode,rule,source_kind,target_kind)
SELECT '/delivery/caller',target,kind,mode,rule,'special','repo' FROM graph_edges
WHERE source='/delivery/merger' AND target=OLD.id AND kind<>'accepts';
DELETE FROM graph_edges WHERE source='/delivery/merger' AND target=OLD.id AND kind<>'accepts';
INSERT INTO gateway_state(key,value,updated_at)
 VALUES('settings_revision', CAST(COALESCE((SELECT CAST(value AS INTEGER) FROM gateway_state WHERE key='settings_revision'),0)+1 AS TEXT), 0)
 ON CONFLICT(key) DO UPDATE SET value=excluded.value;
END;
DROP TABLE setting_history;
DELETE FROM gateway_state WHERE key='settings_network_token';
DROP TABLE charter_drafts;
DROP TABLE graph_history;
DROP TABLE member_blocked_notices;
DROP TABLE project_bar_rules;
DROP TABLE standing_orders_fts;
DROP TABLE standing_order_history;
DROP TABLE standing_orders;
DROP TRIGGER delivery_evidence_ends_wait;
DROP TRIGGER settings_token_agent_tombstone;
DROP INDEX worker_starts_legacy_ref;
ALTER TABLE repos DROP COLUMN settings_token;
ALTER TABLE repos DROP COLUMN bar_next;
ALTER TABLE agents DROP COLUMN settings_token;
ALTER TABLE agents DROP COLUMN lead_level;
ALTER TABLE worker_starts DROP COLUMN brief_hash;
ALTER TABLE worker_starts DROP COLUMN legacy_ref;
ALTER TABLE worker_starts DROP COLUMN not_attempted_at;
ALTER TABLE worker_starts DROP COLUMN owner_choice;
ALTER TABLE worker_starts DROP COLUMN task_key;
ALTER TABLE oauth_pending DROP COLUMN browser_expires_at;
ALTER TABLE oauth_pending DROP COLUMN browser_hash;
ALTER TABLE friction DROP COLUMN digest_id;
ALTER TABLE messages DROP COLUMN handed_off_by;
ALTER TABLE messages DROP COLUMN reminded;
ALTER TABLE delivery_step_tasks DROP COLUMN last_notice_due_at;
ALTER TABLE delivery_step_tasks DROP COLUMN stuck_notified;
ALTER TABLE delivery_step_tasks DROP COLUMN waiting_at;
ALTER TABLE delivery_step_tasks DROP COLUMN waiting_reason;
ALTER TABLE delivery_step_tasks DROP COLUMN waiting_until;
ALTER TABLE delivery_changes DROP COLUMN risk;
ALTER TABLE delivery_changes DROP COLUMN sensitive_path;
ALTER TABLE worker_runs DROP COLUMN offered_at;
ALTER TABLE worker_runs DROP COLUMN rate_asked;
ALTER TABLE worker_runs DROP COLUMN struggle_capped;
ALTER TABLE worker_runs DROP COLUMN struggle_env;
ALTER TABLE worker_runs DROP COLUMN struggle_exploration;
ALTER TABLE worker_runs DROP COLUMN struggle_failed;
ALTER TABLE worker_runs DROP COLUMN struggle_repeats;
ALTER TABLE worker_runs DROP COLUMN struggle_retries;
ALTER TABLE worker_runs DROP COLUMN struggle_top;
ALTER TABLE worker_runs DROP COLUMN struggle_trace;
ALTER TABLE sessions DROP COLUMN rate_asked;
ALTER TABLE sessions DROP COLUMN rate_offered_at;
ALTER TABLE graph_outcomes DROP COLUMN overruled;
ALTER TABLE graph_outcomes DROP COLUMN redirect_to`,
}

// vacuumAfterVersion is the migration whose upgrade leaves the most free
// pages. A file that crosses it is vacuumed once, right after the steps, and
// not on the weekly schedule of MaybeVacuum. VACUUM cannot run inside the
// transaction of a step, so it is a separate statement (vacuumAfterUpgrade).
const vacuumAfterVersion = 280

// stmtCacheSize is how many prepared statements the connection keeps. The
// gateway runs a few hundred different statements.
const stmtCacheSize = 1024

// connPragmas holds the writer's settings only. Read connections use
// readConnPragmas in store_pool.go, with a smaller cache. Both settings are per
// connection, so each connection needs them in its own DSN. SQLite's default
// page cache is 2 MB, far smaller than the database, so most page reads miss it.
// A negative cache_size is in KiB: this allows 64 MB for the writer. temp_store
// keeps the temporary b-trees of sorts in memory too.
const connPragmas = "&_pragma=cache_size(-65536)&_pragma=temp_store(memory)"

// freshDatabaseSeed is nil in every release. The gateway tests set it so a new
// database file starts as a copy of one template that was migrated once per
// process: every ALTER TABLE makes SQLite parse the whole schema again, which
// costs about 10 seconds for a fresh database under the race detector.
var freshDatabaseSeed func(path string) error

// OpenStore opens (or creates) the database at path and migrates it.
func OpenStore(path string) (*Store, error) {
	return openStoreWith(path, storeOpen{seed: freshDatabaseSeed})
}

// openStore is OpenStore with the seed chosen by the caller. A test that
// checks the real migration of an empty file passes nil.
func openStore(path string, seed func(path string) error) (*Store, error) {
	return openStoreWith(path, storeOpen{seed: seed})
}

// storeOpen chooses the parts of the open that differ between the gateway and
// the tools that read a store directly.
type storeOpen struct {
	startup *StartupTimes
	seed    func(path string) error
	// upgradeBackup makes an older file get the automatic backup before the
	// migration. Only the gateway turns it on: a test or repair tool that opens
	// a file directly has no gateway keys or skill repository to copy.
	upgradeBackup bool
	version       string
	logf          func(event string, kv ...any)
	now           func() time.Time
	// migrations replaces the package list. It is nil in every release; a
	// test passes a synthetic step after the baseline.
	migrations []string
	// vfs names the SQLite VFS of the connections that write to disk. Empty is
	// the default; a test passes one with a slow fsync.
	vfs string
}

func openStoreWith(path string, o storeOpen) (*Store, error) {
	if o.startup != nil {
		o.startup.Open = time.Now()
	}
	if o.now == nil {
		o.now = time.Now
	}
	if o.logf == nil {
		o.logf = func(string, ...any) {}
	}
	// The file is private from the start; SQLite gives -wal and -shm its mode.
	if err := dbfile.Create(path); err != nil {
		return nil, err
	}
	if o.seed != nil {
		if err := o.seed(path); err != nil {
			return nil, err
		}
	}
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	if o.vfs != "" {
		dsn += "&vfs=" + o.vfs
	}
	checkpointDSN := dsn
	// The checkpointer does this, never a commit (checkpoint.go).
	dsn += "&_pragma=wal_autocheckpoint(0)" + connPragmas
	// The connection keeps the prepared statements of its recent SQL texts, so
	// the gateway does not parse the same statements again on every call.
	connector, err := sqlitecache.New(dsn, stmtCacheSize)
	if err != nil {
		return nil, err
	}
	wdb := sql.OpenDB(connector)
	// One connection keeps writes serialized and avoids lock errors. Reads run
	// on a pool of read-only connections that opens at the end (see openReadPool).
	wdb.SetMaxOpenConns(1)
	s := &Store{db: &storeDB{w: wdb}, connector: connector, convEpoch: newConversationEpoch(), path: path, now: o.now, logf: o.logf, buckets: map[string]*bucket{}}
	db := s.db
	steps := o.migrations
	if steps == nil {
		steps = migrations
	}
	if o.startup != nil {
		o.startup.Backup = time.Now()
	}
	if o.upgradeBackup {
		if err := s.backupOldStoreBeforeUpgrade(o.version, baselineSchemaVersion+len(steps)); err != nil {
			db.Close()
			return nil, err
		}
	}
	if o.startup != nil {
		o.startup.Migrate = time.Now()
	}
	from, err := s.migrate(steps)
	if err != nil {
		db.Close()
		return nil, err
	}
	// Best effort: the steps are committed, and a failed vacuum only leaves
	// the free pages for the weekly MaybeVacuum.
	if err := s.vacuumAfterUpgrade(from, baselineSchemaVersion+len(steps)); err != nil {
		o.logf("db.vacuum_failed", "err", err)
	}
	if o.startup != nil {
		o.startup.Migrated = time.Now()
	}
	// applyPending asks for replies from a recipient to a sender. Without this
	// index each request scans every message to that recipient. Created here
	// and not as a versioned migration.
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS messages_pair ON messages (sender, recipient, type)`); err != nil {
		db.Close()
		return nil, fmt.Errorf("messages pair index: %w", err)
	}
	if err := s.loadGraphRefs(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.resetStartingStarts(); err != nil {
		db.Close()
		return nil, fmt.Errorf("reset starting starts: %w", err)
	}
	if err := s.repairExternalDone(); err != nil {
		db.Close()
		return nil, fmt.Errorf("external merge repair: %w", err)
	}
	if err := s.backfillDeliveryTasks(); err != nil {
		db.Close()
		return nil, fmt.Errorf("delivery task backfill: %w", err)
	}
	if err := s.retireObsoleteNotices(); err != nil {
		db.Close()
		return nil, fmt.Errorf("retire obsolete notices: %w", err)
	}
	// Fix files that an older version made with the default mode.
	if err := dbfile.Secure(path); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.refreshPicker(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.openReadPool(); err != nil {
		db.Close()
		return nil, err
	}
	// Last, so no earlier failure has a goroutine to stop. o.logf and not
	// s.logf: the gateway replaces s.logf after the open.
	if s.ckpt, err = startCheckpointer(checkpointDSN, o.logf); err != nil {
		db.Close()
		return nil, fmt.Errorf("checkpointer: %w", err)
	}
	// The first binding check compares with the stamp of an opened store, so a
	// start does not announce a change nobody made.
	s.bindingLast = s.readStamp(bindingTables)
	return s, nil
}

// Close stops the checkpointer first, so the writer is the last connection and
// its close checkpoints what is left.
func (s *Store) Close() error {
	if s.ckpt != nil {
		s.ckpt.close()
	}
	return s.db.Close()
}

// migrate brings the file to the version after steps: an empty file gets the
// baseline, then each step after the baseline runs in order. It returns the
// version the file had before, 0 for an empty file.
func (s *Store) migrate(steps []string) (from int, err error) {
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS schema_version (version INTEGER NOT NULL)`); err != nil {
		return 0, err
	}
	var cur int
	if err := s.db.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_version`).Scan(&cur); err != nil {
		return 0, err
	}
	from = cur
	latest := baselineSchemaVersion + len(steps)
	// A database from a newer release may hold tables, columns and triggers
	// this binary does not know. Opening it would silently drop the rules the
	// newer code enforced, so refuse and let the owner restore its backup.
	if cur > latest {
		return from, fmt.Errorf("gateway.db schema version %d is newer than this agent-net (knows %d); upgrade agent-net or restore the backup taken before the upgrade", cur, latest)
	}
	// The steps from an older file to the baseline are no longer in this
	// binary. Nothing is changed, so the owner can upgrade through the last
	// release that has them.
	if cur > 0 && cur < baselineSchemaVersion {
		return from, fmt.Errorf("gateway.db schema version %d is older than this agent-net can upgrade (needs %d); install agent-net %s, start the gateway once so it upgrades the file, then install this version", cur, baselineSchemaVersion, baselineRelease)
	}
	if cur == 0 {
		if err := s.applyStep(baselineSchemaVersion, baselineSchema); err != nil {
			return from, fmt.Errorf("baseline schema: %w", err)
		}
		cur = baselineSchemaVersion
	}
	for v := cur; v < latest; v++ {
		if err := s.applyStep(v+1, steps[v-baselineSchemaVersion]); err != nil {
			return from, fmt.Errorf("migration %d: %w", v+1, err)
		}
	}
	s.repoFolded.Store(true)
	return from, nil
}

// vacuumAfterUpgrade runs one VACUUM when this open took a file across
// vacuumAfterVersion. The dropped tables and columns leave their pages free,
// and a vacuum is the only way to give them back to the disk. A new file, or
// one already past that version, has nothing to give back. The read pool is
// not open yet, so no reader holds the file.
func (s *Store) vacuumAfterUpgrade(from, latest int) error {
	if from == 0 || from >= vacuumAfterVersion || latest < vacuumAfterVersion {
		return nil
	}
	before := fileSize(s.path)
	if _, err := s.db.Exec(`VACUUM`); err != nil {
		return err
	}
	s.checkpoint()
	s.logf("db.vacuum", "before", before, "after", fileSize(s.path), "after_version", vacuumAfterVersion)
	return nil
}

// applyStep runs stmt and records version in one transaction, so a failed
// step leaves the file at the version before it.
func (s *Store) applyStep(version int, stmt string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(stmt); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO schema_version (version) VALUES (?)`, version); err != nil {
		return err
	}
	return tx.Commit()
}

// SchemaVersion returns the highest applied migration.
func (s *Store) SchemaVersion() (int, error) {
	var v int
	// The writer answers: the version is what the file says now, and the
	// guard that refuses a newer file runs there too.
	err := s.db.w.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_version`).Scan(&v)
	return v, err
}

func hashHex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func (s *Store) event(q execer, kind, nodeID, sessionID, messageID, detail string) {
	q.Exec(`INSERT INTO events (at, kind, node_id, session_id, message_id, detail) VALUES (?,?,?,?,?,?)`,
		s.now().UnixNano(), kind, nodeID, sessionID, messageID, detail)
}

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// Event appends an audit record.
func (s *Store) Event(kind, nodeID, sessionID, messageID, detail string) {
	s.event(s.db, kind, nodeID, sessionID, messageID, detail)
}

// Events returns audit records of one kind, oldest first.
func (s *Store) Events(kind string) ([]string, error) {
	rows, err := s.db.Query(`SELECT detail FROM events WHERE kind = ? ORDER BY id`, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ---- enrollment ----

const codeAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"

// CreateEnrollCode makes a one-time code, stored hashed in an invited node row.
func (s *Store) CreateEnrollCode(ttl time.Duration) (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	code := make([]byte, 8)
	for i := range b {
		code[i] = codeAlphabet[int(b[i])%32]
	}
	id := protocol.NewID("n")
	_, err := s.db.Exec(`INSERT INTO nodes (id, hostname, reported_hostname, os, token_hash, created_at, state, code_hash, expires_at, used_at)
		VALUES (?, '', '', '', ?, ?, 'invited', ?, ?, 0)`,
		id, "invited:"+id, s.now().UnixNano(), hashHex(string(code)), s.now().Add(ttl).UnixNano())
	return string(code), err
}

// EnrollCodeValid reports whether a code is unexpired and unused, without
// consuming it.
func (s *Store) EnrollCodeValid(code string) (bool, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM nodes WHERE code_hash = ? AND state = 'invited' AND used_at = 0 AND expires_at > ?`,
		hashHex(code), s.now().UnixNano()).Scan(&n)
	return n == 1, err
}

// ConsumeEnrollCode returns true once for a valid, unexpired, unused code.
func (s *Store) ConsumeEnrollCode(code string) (bool, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	now := s.now().UnixNano()
	res, err := s.db.Exec(`UPDATE nodes SET used_at = ? WHERE code_hash = ? AND state = 'invited' AND used_at = 0 AND expires_at > ?`,
		now, hashHex(code), now)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *Store) CreateNode(hostname, osName string) (nodeID, token string, err error) {
	nodeID = protocol.NewID("n")
	token = protocol.NewToken()
	_, err = s.db.Exec(`INSERT INTO nodes (id, hostname, reported_hostname, os, token_hash, created_at) VALUES (?,?,?,?,?,?)`,
		nodeID, hostname, hostname, osName, hashHex(token), s.now().UnixNano())
	if err == nil {
		s.Event("node.enrolled", nodeID, "", "", hostname)
	}
	return
}

func (s *Store) NodeByToken(token string) (nodeID string, ok bool, err error) {
	// The lookup is a plain read, so it runs on the read pool. It used to run
	// in a transaction on the writer connection: every request that checks a
	// token (all the HTTP reads of a daemon) then waited behind each write.
	hash := hashHex(token)
	var pending string
	err = s.db.QueryRow(`SELECT id,pending_token_hash FROM nodes WHERE removed=0 AND state='enrolled' AND (token_hash=? OR pending_token_hash=?)`, hash, hash).Scan(&nodeID, &pending)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if pending == hash {
		// A reconnect proves that the daemon saved the staged token, even if
		// its acknowledgement was lost. Only this rare step writes. It names
		// the token it saw, so a change in between is not overwritten.
		if _, err = s.db.Exec(`UPDATE nodes SET token_hash=pending_token_hash,pending_token_hash='' WHERE id=? AND pending_token_hash=?`, nodeID, hash); err != nil {
			return "", false, err
		}
	}
	return nodeID, true, nil
}

// SetNodeHostname stores the host name a daemon reported. The column hostname
// is the name every listing uses: it stays the owner's display name when one
// is set (decision 0015), and follows the reported name otherwise.
func (s *Store) SetNodeHostname(nodeID, hostname string) error {
	if hostname == "" {
		return nil
	}
	_, err := s.db.Exec(`UPDATE nodes SET reported_hostname = ?,
		hostname = CASE WHEN display_name != '' THEN display_name ELSE ? END WHERE id = ?`, hostname, hostname, nodeID)
	return err
}

// ---- sessions ----

// newSession is a session the gateway saw for the first time.
type newSession struct {
	id   string
	node string
	in   protocol.SessionInfo
}

// upsertSession stores one session. created is true for a session the gateway
// did not know.
func (s *Store) upsertSession(q interface {
	execer
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
}, nodeID string, in protocol.SessionInfo, cto ...bool) (id string, created bool, err error) {
	if in.Harness == "bot" {
		return "", false, reject("bot sessions are reserved for connected apps")
	}
	if in.Harness == "cto" && (len(cto) == 0 || !cto[0]) {
		return "", false, reject("CTO session requires owner registration")
	}
	if in.Harness == "" || in.NativeID == "" {
		return "", false, reject("session needs harness and native_id")
	}
	if in.Status == "" {
		in.Status = "unknown"
	}
	// A resumed worker may get a new native ID. Only its own node may
	// rebind its offline record, and the worker ID must still match.
	if in.Worker != nil && validSessionID(in.SessionID) {
		_, err := q.Exec(`UPDATE sessions SET native_id=? WHERE id=? AND node_id=? AND harness=? AND online=0 AND CASE WHEN json_valid(worker) THEN json_extract(worker, '$.id') END=? AND native_id<>? AND NOT EXISTS (SELECT 1 FROM sessions WHERE node_id=? AND harness=? AND native_id=?)`,
			in.NativeID, in.SessionID, nodeID, in.Harness, in.Worker.ID, in.NativeID, nodeID, in.Harness, in.NativeID)
		if err != nil {
			return "", false, err
		}
	}
	var knownID, knownName, knownWaiting, knownStatus, knownReplaced string
	var knownFixed bool
	var knownStopped int64
	var knownOnline bool
	err = q.QueryRow(`SELECT id, name, waiting, status, replaced_by, name_fixed, worker_stopped_at, online FROM sessions WHERE node_id=? AND harness=? AND native_id=?`,
		nodeID, in.Harness, in.NativeID).Scan(&knownID, &knownName, &knownWaiting, &knownStatus, &knownReplaced, &knownFixed, &knownStopped, &knownOnline)
	known := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	if known && knownReplaced != "" {
		return knownID, false, nil
	}
	// A stopped worker stays ended. Its machine may still report the harness
	// session (a view of its conversation, or a report sent before the kill
	// landed); none of that brings it back online or makes it a plain session.
	if known && knownStopped > 0 {
		return knownID, false, nil
	}
	if known && in.Harness == "opencode" && in.Worker == nil {
		var closed int64
		if err := q.QueryRow(`SELECT closed_at FROM sessions WHERE id=?`, knownID).Scan(&closed); err != nil {
			return "", false, err
		}
		if closed > 0 {
			if in.OpenCodeActivity <= closed {
				return knownID, false, nil
			}
			if _, err := q.Exec(`UPDATE sessions SET closed_at=0 WHERE id=?`, knownID); err != nil {
				return "", false, err
			}
		}
	}
	if known && in.Worker != nil && in.Worker.RunGeneration > 0 {
		var current int
		if err := q.QueryRow(`SELECT worker_run_generation FROM sessions WHERE id=?`, knownID).Scan(&current); err != nil {
			return "", false, err
		}
		if in.Worker.RunGeneration < current {
			return knownID, false, nil
		}
		if in.Worker.RunGeneration > current {
			if _, err := q.Exec(`UPDATE sessions SET worker_run_generation=?, worker_run_active=1 WHERE id=?`, in.Worker.RunGeneration, knownID); err != nil {
				return "", false, err
			}
		}
	}
	now := s.now().UnixNano()
	// Mode and model come from a daemon. Keep only values that make sense.
	if !protocol.ValidMode(in.Mode) {
		in.Mode = ""
	}
	in.Model = protocol.CleanModel(in.Model)
	// The owner pseudo-session is the person at a machine. A daemon makes one
	// per machine, with this fixed native ID, and it is never a worker.
	if protocol.IsOwner(in.Harness) {
		if in.NativeID != protocol.OwnerNativeID {
			return "", false, reject("an owner session must have native_id %q", protocol.OwnerNativeID)
		}
		in.Worker = nil
	}
	worker := ""
	var workerStarted int64
	if in.Worker != nil {
		raw, err := json.Marshal(in.Worker)
		if err != nil {
			return "", false, err
		}
		worker = string(raw)
		workerStarted = in.Worker.StartedAt * int64(time.Second)
	}
	workerTitle := ""
	if in.Worker != nil {
		workerTitle = in.Worker.Title
	}
	in.Repo.Description = protocol.CleanDescription(in.Repo.Description)
	// The name is the project's (decision 0024); the harness name is only a
	// title for the TASK column. The owner pseudo-session keeps its own name.
	name := ""
	if in.Harness == "cto" {
		name = "CTO"
	} else if protocol.IsOwner(in.Harness) {
		name = protocol.CleanModel(in.Name)
	} else if knownFixed {
		name = knownName // set by the owner or the merger
	} else if name, err = chooseSessionName(q, nodeID, knownID, knownName, knownReplaced != "", in); err != nil {
		return "", false, err
	}
	title := protocol.CleanModel(in.Name)
	if protocol.IsOwner(in.Harness) {
		title = ""
	}
	// A new record gets the ID the daemon asks for when that ID looks right
	// and nobody uses it: a worker whose record was lost keeps its ID.
	// Cleanup may delete a known row between the lookup and the insert.
	// Reuse its ID even if the insert no longer hits the uniqueness conflict.
	newID := knownID
	if !known {
		newID = protocol.NewID("s")
	}
	if !known && validSessionID(in.SessionID) {
		var used int
		if err := q.QueryRow(`SELECT COUNT(*) FROM sessions WHERE id = ?`, in.SessionID).Scan(&used); err != nil {
			return "", false, err
		}
		if used == 0 {
			newID = in.SessionID
		}
	}
	waiting := ""
	if w := protocol.CleanWaiting(in.Waiting); w != nil {
		keepWaitSince(knownWaiting, w)
		if w.Since == 0 {
			w.Since = s.now().Unix()
		}
		if b, err := json.Marshal(w); err == nil {
			waiting = string(b)
		}
	}
	lastActive := in.LastActive * int64(time.Second)
	// An exited harness has no live harness even when its process and session
	// file survive: a Claude background session keeps both after /exit, so
	// discovery still lists it. Nothing can be delivered or attached to it,
	// and the owner resumes it from that offline row. This is the one place a
	// session's online flag is set from the status its harness reports.
	online := 1
	if in.Status == "exited" {
		online = 0
	}
	_, err = q.Exec(`INSERT INTO sessions (id, node_id, harness, native_id, name, title, cwd, pid, status, delivery, last_seen, last_active, online,
		repo_root, repo_project, repo_remote, repo_branch, repo_worktree, mode, model, worker, worker_title, repo_description, worker_started,
tools_version, tools_old, created_at, waiting, graph_excluded, no_project, harness_activity, idle_compacted_at, last_compacted_reason, limited_until, limited_reason, turn_error, turn_error_at, requested_model, warning)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT (node_id, harness, native_id) DO UPDATE SET
		name=excluded.name, title=excluded.title, cwd=excluded.cwd, pid=excluded.pid,
		-- A worker whose run is over stays ended. A late session sync from its
		-- machine still lists the harness session for a moment; registering
		-- that as online and busy would undo the end report. Only an explicit
		-- resume (SetWorkerRunActive) lets the registration bring it back.
		status=CASE WHEN sessions.worker<>'' AND sessions.worker_run_active=0 AND sessions.status='ended'
			THEN 'ended' ELSE excluded.status END,
		delivery=excluded.delivery, harness_lost=0,
		last_seen=CASE WHEN sessions.worker<>'' AND sessions.worker_run_active=0 AND sessions.status='ended'
			THEN sessions.last_seen ELSE excluded.last_seen END,
		online=CASE WHEN sessions.worker<>'' AND sessions.worker_run_active=0 AND sessions.status='ended'
			THEN 0 ELSE excluded.online END, archived_at=0,
		last_active=MAX(sessions.last_active, excluded.last_active),
		harness_activity=MAX(sessions.harness_activity, ?,
			CASE WHEN excluded.status='busy' AND sessions.status<>'busy' THEN excluded.last_seen ELSE 0 END),
		repo_root=excluded.repo_root,
		repo_project=excluded.repo_project,
		repo_remote=excluded.repo_remote, repo_branch=excluded.repo_branch,
		repo_worktree=excluded.repo_worktree, mode=excluded.mode, model=excluded.model, worker=excluded.worker,
		worker_title=excluded.worker_title,
		repo_description=excluded.repo_description, worker_started=excluded.worker_started,
		tools_version=excluded.tools_version, tools_old=excluded.tools_old, waiting=excluded.waiting, graph_excluded=excluded.graph_excluded,
		no_project=excluded.no_project, idle_compacted_at=excluded.idle_compacted_at,
		last_compacted_reason=excluded.last_compacted_reason,
		limited_until=excluded.limited_until, limited_reason=excluded.limited_reason,
		turn_error=excluded.turn_error, turn_error_at=excluded.turn_error_at, warning=excluded.warning,
		-- The daemon knows the model it asked for only while the start it
		-- launched is in memory. A report without one keeps the stored ask.
		requested_model=CASE WHEN excluded.requested_model<>'' THEN excluded.requested_model ELSE sessions.requested_model END,
		worker_run_active=CASE WHEN sessions.worker<>'' AND sessions.worker_run_active=0 AND sessions.status='ended'
			THEN 0 WHEN sessions.online=0 AND excluded.online=1 THEN 1 ELSE sessions.worker_run_active END,
		-- A stood-down session that comes online again was started by the
		-- owner or the CTO, since nothing wakes it: the mark is over.
		stood_down=CASE WHEN sessions.online=0 AND excluded.online=1 THEN '' ELSE sessions.stood_down END,
		stood_down_for=CASE WHEN sessions.online=0 AND excluded.online=1 THEN '' ELSE sessions.stood_down_for END,
		-- A session that runs again has a folder.
		folder_gone_at=CASE WHEN excluded.online=1 THEN 0 ELSE sessions.folder_gone_at END`,
		newID, nodeID, in.Harness, in.NativeID, name, title, in.Cwd, in.PID, in.Status, in.Delivery, now, lastActive, online,
		in.Repo.Root, in.Repo.Project, in.Repo.Remote, in.Repo.Branch, in.Repo.Worktree, in.Mode, in.Model, worker, workerTitle,
		in.Repo.Description, workerStarted, protocol.CleanModel(in.ToolsVersion), boolInt(in.ToolsOld), now, waiting,
		graphExclusion(in.GraphExcluded, in.GraphChecked), boolInt(in.NoProject),
		max(in.HarnessActivity*int64(time.Second), busyInitialActivity(in.Status, now)),
		in.LastCompactedAt, in.LastCompactedReason, in.LimitedUntil, protocol.CleanModel(in.LimitedReason),
		protocol.CleanWaitingText(in.TurnError), in.TurnErrorAt, protocol.CleanModel(in.RequestedModel),
		protocol.CleanWaitingText(in.Warning), in.HarnessActivity*int64(time.Second))
	if err != nil {
		return "", false, err
	}
	err = q.QueryRow(`SELECT id FROM sessions WHERE node_id=? AND harness=? AND native_id=?`,
		nodeID, in.Harness, in.NativeID).Scan(&id)
	if err != nil {
		return "", false, err
	}
	if err := setBusySince(q, id, in.Status, knownStatus, now); err != nil {
		return "", false, err
	}
	// A session that registers online has been woken, whatever an earlier
	// wake wait concluded. Leaving the failure would tell senders it cannot
	// be woken the next time it is offline.
	if online == 1 {
		if _, err := q.Exec(`UPDATE sessions SET wake_failed_at=0,wake_failed_reason='' WHERE id=? AND wake_failed_at>0`, id); err != nil {
			return "", false, err
		}
	}
	if in.Worker != nil && in.Worker.RunGeneration > 0 {
		if _, err := q.Exec(`UPDATE sessions SET worker_run_generation=MAX(worker_run_generation,?) WHERE id=?`, in.Worker.RunGeneration, id); err != nil {
			return "", false, err
		}
	}
	// A new progress report clears the stall mark without waiting for the
	// minute sweep. A pending delivery keeps it until its ack.
	_, err = q.Exec(sqlStalledReset, id, id, id)
	if err != nil {
		return "", false, err
	}
	// Triggers from the repo migration have now created any new repo records.
	// A sync may update the repo context but must not replace a selected agent.
	_, err = q.Exec(`UPDATE sessions SET
		repo_id=CASE WHEN harness IN ('cto','owner') THEN NULL ELSE (SELECT id FROM repos WHERE id=COALESCE(NULLIF(repo_project,''),announced_project)) END,
		agent_id=CASE WHEN harness='cto' THEN 'cto' WHEN harness='owner' OR worker<>'' THEN NULL ELSE agent_id END
		WHERE id=?`, id)
	if err != nil {
		return "", false, err
	}
	if !known && in.Worker == nil && in.Replaces != "" && in.Harness != "cto" && !protocol.IsOwner(in.Harness) {
		// A conversation that took over another one is born in that one's
		// Agent. Without this it takes a default first, and while the old lead
		// is only offline the default is the member Agent, which a Repo with
		// none gets made on the spot.
		if _, err = q.Exec(`UPDATE sessions SET agent_id=(SELECT p.agent_id FROM sessions p
			WHERE p.node_id=? AND p.harness=? AND p.native_id=? AND p.id<>sessions.id AND p.worker='' AND p.replaced_by='' AND p.agent_id<>'')
			WHERE id=? AND agent_id IS NULL`, nodeID, in.Harness, in.Replaces, id); err != nil {
			return "", false, err
		}
	}
	if in.Worker == nil && in.Harness != "cto" && !protocol.IsOwner(in.Harness) {
		if err = s.assignDefaultSessionAgentsQ(q, `id=?`, id); err != nil {
			return "", false, err
		}
	}
	// A new session ends the launch hold it used. Codex can hand a terminal to
	// the owner before it has a native ID, so a new session without a match
	// ends the oldest unnamed hold of its repo.
	var repo string
	if !known && in.Worker == nil {
		if err = q.QueryRow(`SELECT COALESCE(repo_id,'') FROM sessions WHERE id=?`, id).Scan(&repo); err != nil {
			return "", false, err
		}
	}
	reserved := s.releaseRepoHold(nodeID, in.Harness, in.NativeID, repo)
	// A new record says who started it: agent-net for a worker, the CTO and
	// a start it reserved; the column default says the owner for the rest.
	if !known && (in.Worker != nil || in.Harness == "cto" || reserved) {
		if _, err = q.Exec(`UPDATE sessions SET started_by=? WHERE id=?`, protocol.StartedByAgentNet, id); err != nil {
			return "", false, err
		}
	}
	if err := s.applyStartedAgent(q, nodeID, in, id, known); err != nil {
		return "", false, err
	}
	if !known && in.Worker == nil && in.Harness != "cto" && in.Harness != "bot" && !protocol.IsOwner(in.Harness) {
		if err := s.keepLeadOfSessionTx(q, id); err != nil {
			return "", false, err
		}
	}
	if online == 1 && !knownOnline && in.Worker == nil {
		if err := s.takeGoneLeadTx(q, id); err != nil {
			return "", false, err
		}
		// A session that was archived while offline comes back with its
		// archive cleared; its Agent may have lost the pin then. Keep I1 for
		// the Agent it holds now, so the resumed session leads again. A short
		// restart of the only session finds its own pin still in place.
		if err := s.keepLeadOfSessionTx(q, id); err != nil {
			return "", false, err
		}
	}
	if err := s.updateFailedAgentSession(q, nodeID, in.Harness, in.NativeID, id); err != nil {
		return "", false, err
	}
	if err = checkActiveSessionIdentity(q, id); err != nil {
		return "", false, err
	}
	// The owner session is the person, not a new agent: no session.new for it.
	fresh := !known && !protocol.IsOwner(in.Harness)
	if fresh {
		s.event(q, "session.new", nodeID, id, "", sessionDetail(in, name))
	}
	if in.Worker != nil && in.Worker.StartRef != "" {
		_, _ = q.Exec(`UPDATE worker_starts SET session_id=? WHERE ref=? AND node_id=? AND owner=? AND session_id=''`,
			id, in.Worker.StartRef, nodeID, in.Worker.Owner)
	}
	return id, fresh, nil
}

// sessionBaseName is the base of a session's name: the project the daemon
// found (the main working tree, decision 0003), or the folder it runs in. A
// very old daemon that sends neither keeps the name it reported.
func sessionBaseName(in protocol.SessionInfo) string {
	name := strings.TrimSpace(in.Repo.Project)
	if name == "" {
		if cwd := strings.TrimSpace(in.Cwd); cwd != "" {
			name = filepath.Base(filepath.Clean(cwd))
		}
	}
	if name == "" || name == "." || name == string(filepath.Separator) {
		name = strings.TrimSpace(in.Name)
	}
	if name = protocol.CleanModel(name); name == "" {
		name = in.Harness
	}
	if name == "" {
		name = "session"
	}
	return name
}

// automaticName is the candidate name for a session: the base, then " 2",
// " 3"; a worker is "<base> worker 1", "worker 2".
func automaticName(base string, worker bool, n int) string {
	if worker {
		return base + " worker " + strconv.Itoa(n)
	}
	if n <= 1 {
		return base
	}
	return base + " " + strconv.Itoa(n)
}

// isAutomaticName says whether name is one of the automatic names of this
// base, so a reporting session keeps it and a renamed project does not.
func isAutomaticName(name, base string, worker bool) bool {
	if worker {
		rest, ok := strings.CutPrefix(name, base+" worker ")
		if !ok {
			return false
		}
		n, err := strconv.Atoi(rest)
		return err == nil && n >= 1 && strconv.Itoa(n) == rest
	}
	if name == base {
		return true
	}
	rest, ok := strings.CutPrefix(name, base+" ")
	if !ok {
		return false
	}
	n, err := strconv.Atoi(rest)
	return err == nil && n >= 2 && strconv.Itoa(n) == rest
}

// chooseSessionName gives a session its name. A live session keeps the name it
// has while it fits its project. A new session, or one whose name another live
// session took while it was away, gets the lowest free number. Only live
// sessions hold a name (decision 0024). A replaced record is history for the
// session that took over. One that reports as exited stays offline and keeps
// its name. One that comes back online keeps its old name only while no other
// live session holds it: its harness can still list the old conversation, and
// a live holder must not be renumbered.
func chooseSessionName(q interface {
	Query(string, ...any) (*sql.Rows, error)
}, nodeID, sessionID, current string, replaced bool, in protocol.SessionInfo) (string, error) {
	if replaced && current != "" && in.Status == "exited" {
		return current, nil
	}
	base, worker := sessionBaseName(in), in.Worker != nil
	used := map[string]bool{"CTO": true}
	query, args := sessionNameQuery(nodeID, sessionID, in)
	rows, err := q.Query(query, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var name, node, harness, mode, workerJSON string
		var online, pid int
		if err := rows.Scan(&name, &online, &node, &harness, &mode, &pid, &workerJSON); err != nil {
			return "", err
		}
		// Before the first TUI report there may be no foreground row to join.
		// Ignore its SDK helpers, and repair a suffix they previously caused.
		if in.Harness == "pi" && in.Mode == protocol.ModeForeground && in.PID > 0 &&
			node == nodeID && harness == "pi" && mode == protocol.ModeBackground && pid == in.PID && workerJSON == "" {
			if name == base {
				current = ""
			}
			continue
		}
		if online == 1 && name != "" {
			used[name] = true
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if current != "" && !used[current] && (replaced || isAutomaticName(current, base, worker)) {
		return current, nil
	}
	first := 1
	if !worker {
		first = 0 // the base itself is the first name, then " 2"
	}
	for n := first; ; n++ {
		name := automaticName(base, worker, n)
		if !used[name] {
			return name, nil
		}
	}
}

func sessionDetail(in protocol.SessionInfo, name string) string {
	return strings.TrimPrefix(pairs("harness", in.Harness, "name", name, "title", in.Name, "project", in.Repo.Project,
		"branch", in.Repo.Branch, "cwd", in.Cwd), " ")
}

// logNewSessions writes the session.new log lines, after the transaction that
// stored them has committed.
func (s *Store) logNewSessions(list []newSession) {
	for _, n := range list {
		host := s.hostname(n.node)
		var name string
		s.db.QueryRow(`SELECT name FROM sessions WHERE id = ?`, n.id).Scan(&name)
		s.logf("session.new", "session", n.id, "node", n.node, "host", host, "harness", n.in.Harness,
			"name", name, "title", n.in.Name, "pid", n.in.PID, "cwd", n.in.Cwd, "project", n.in.Repo.Project,
			"git_root", n.in.Repo.Root, "worktree", n.in.Repo.Worktree, "remote", n.in.Repo.Remote, "branch", n.in.Repo.Branch)
	}
}

func (s *Store) hostname(nodeID string) string {
	var h string
	s.db.QueryRow(`SELECT hostname FROM nodes WHERE id = ?`, nodeID).Scan(&h)
	return h
}

func (s *Store) UpsertSession(nodeID string, in protocol.SessionInfo) (string, error) {
	id, _, err := s.UpsertSessionReport(nodeID, in)
	return id, err
}

// SyncSessions upserts the full set and marks the node's other sessions offline.
func (s *Store) SyncSessions(nodeID string, in []protocol.SessionInfo) ([]protocol.SessionInfo, error) {
	if _, err := s.ExpireSessionAgentStarts(); err != nil {
		return nil, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	out := make([]protocol.SessionInfo, 0, len(in))
	keep := map[string]bool{}
	var fresh []newSession
	for _, si := range in {
		id, created, err := s.upsertSession(tx, nodeID, si)
		if err != nil {
			return nil, err
		}
		if created {
			fresh = append(fresh, newSession{id, nodeID, si})
		}
		keep[id] = true
		si.SessionID = id
		var merger int
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM repos WHERE merger_session=?)`, id).Scan(&merger); err != nil {
			return nil, err
		}
		explicit := ""
		if merger != 0 {
			explicit = "merger"
		}
		si.Type = protocol.SessionType(si.Harness, si.Worker, explicit)
		out = append(out, si)
	}
	// The registered CTO belongs to this node even when its harness is asleep.
	// A node disconnect marks it offline; its host sync makes it reachable again
	// without allowing a different node to move the identity.
	if _, err := tx.Exec(`UPDATE sessions SET online=1, archived_at=0, status=CASE WHEN online=0 THEN 'dormant' ELSE status END, last_seen=? WHERE node_id=? AND harness='cto' AND id=(SELECT value FROM gateway_state WHERE key='cto_session')`, s.now().UnixNano(), nodeID); err != nil {
		return nil, err
	}
	rows, err := tx.Query(`SELECT id FROM sessions WHERE node_id = ? AND online = 1 AND harness <> 'cto'`, nodeID)
	if err != nil {
		return nil, err
	}
	var stale []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		if !keep[id] {
			stale = append(stale, id)
		}
	}
	rows.Close()
	for _, id := range stale {
		if _, err := tx.Exec(`UPDATE sessions SET online = 0,
			status = CASE WHEN worker<>'' AND worker_run_active=0 THEN 'ended' ELSE status END,
			last_seen = ? WHERE id = ?`, s.now().UnixNano(), id); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.logNewSessions(fresh)
	return out, nil
}

// SetPeerTrust turns peer trust on or off for a session (decision 0012). The
// owner pseudo-session cannot be trusted: it is a person, not an agent. It
// returns false when the session does not exist.
func (s *Store) SetPeerTrust(sessionID string, on bool, validate ...bool) (bool, error) {
	return s.setPeerTrust(sessionID, on, "owner", validate...)
}

func (s *Store) setPeerTrust(sessionID string, on bool, actor string, validate ...bool) (bool, error) {
	a, ok, err := s.Agent(sessionID)
	if err != nil || !ok || a.Harness == protocol.OwnerHarness {
		return false, err
	}
	project := projectOfSession(a)
	if project != "" {
		rule := "normal"
		if on {
			rule = "auto"
		}
		if err := s.SetEdge(protocol.Edge{From: "*", To: project, Kind: "depends", Rule: rule}, actor, validate...); err != nil {
			return false, err
		}
	}
	if len(validate) > 0 && validate[0] {
		return true, nil
	}
	_, err = s.db.Exec(`UPDATE sessions SET peer_trust=? WHERE id=?`, boolInt(on), sessionID)
	return err == nil, err
}

func (s *Store) SessionNode(sessionID string) (string, error) {
	var n string
	err := s.db.QueryRow(`SELECT node_id FROM sessions WHERE id = ?`, sessionID).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return n, err
}

// SetSessionOffline takes a session offline. A worker whose run is over is
// also ended: its last status, often busy, is not the state of an ended
// worker. A worker that only lost its connection keeps its status, because it
// may still be busy.
func (s *Store) SetSessionOffline(nodeID, sessionID string) error {
	_, err := s.db.Exec(`UPDATE sessions SET online = 0, harness_lost=0,
		status = CASE WHEN worker<>'' AND worker_run_active=0 THEN 'ended' ELSE status END,
		last_seen = ? WHERE id = ? AND node_id = ?`, s.now().UnixNano(), sessionID, nodeID)
	return err
}

// SetSessionLost records an unexpected disappearance while a turn was busy.
// It does not decide that the session ended.
func (s *Store) SetSessionLost(nodeID, sessionID string) error {
	_, err := s.db.Exec(`UPDATE sessions SET online=0,harness_lost=CASE WHEN status='busy' AND worker='' THEN 1 ELSE 0 END,last_seen=? WHERE id=? AND node_id=?`, s.now().UnixNano(), sessionID, nodeID)
	return err
}

// SetWorkerSessionEnded records a worker's final state. Merely losing a
// connection uses SetSessionOffline: a disconnected worker may still be busy.
// A later registration after an explicit resume supplies its new live status.
func (s *Store) SetWorkerSessionEnded(nodeID, sessionID string, generation ...int) error {
	gen := 0
	if len(generation) > 0 {
		gen = generation[0]
	}
	result, err := s.db.Exec(`UPDATE sessions SET online = 0, status = 'ended', worker_run_active = 0,
		last_seen = ? WHERE id = ? AND node_id = ? AND (?=0 OR worker_run_generation=?)`, s.now().UnixNano(), sessionID, nodeID, gen, gen)
	if err == nil && gen > 0 && s.logf != nil {
		if n, _ := result.RowsAffected(); n == 0 {
			s.logf("worker.stale_end", "node", nodeID, "session", sessionID, "generation", gen)
		}
	}
	return err
}

// SetWorkerRunActive marks a worker's run as started again. The gateway calls
// it for legacy resumes; new daemons announce the next generation before
// registering the harness in either resume path. A stale generation is ignored.
func (s *Store) SetWorkerRunActive(nodeID, sessionID string, generation ...int) error {
	gen := 0
	if len(generation) > 0 {
		gen = generation[0]
	}
	_, err := s.db.Exec(`UPDATE sessions SET worker_run_active = 1, worker_run_generation=MAX(worker_run_generation,?) WHERE id = ? AND node_id = ? AND worker<>'' AND worker_stopped_at=0 AND (?=0 OR worker_run_generation<=?)`,
		gen, sessionID, nodeID, gen, gen)
	return err
}

// SetSessionWorkerRework keeps the rework counters, the automatic continues and
// the difficulties on a worker's session record. The end report is the reliable
// last word, so the gateway does not depend on the session sync that came before
// it. A session that is not a worker is left alone.
func (s *Store) SetSessionWorkerRework(nodeID, sessionID string, cont, fix int, asked, used string, auto ...int) error {
	var raw string
	err := s.db.QueryRow(`SELECT worker FROM sessions WHERE id = ? AND node_id = ?`, sessionID, nodeID).Scan(&raw)
	if err == sql.ErrNoRows || raw == "" {
		return nil
	}
	if err != nil {
		return err
	}
	var w protocol.WorkerInfo
	if json.Unmarshal([]byte(raw), &w) != nil {
		return nil
	}
	w.Continue, w.Fix = cont, fix
	if len(auto) > 0 {
		w.AutoContinue = auto[0]
	}
	if asked != "" {
		w.DifficultyAsked = asked
	}
	if used != "" {
		w.DifficultyUsed = used
	}
	b, err := json.Marshal(w)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE sessions SET worker = ? WHERE id = ? AND node_id = ?`, string(b), sessionID, nodeID)
	return err
}

// CleanWorkers deletes the worker records of a node that are offline and
// whose worker started longer ago than age. A record with no start time was
// kept by a gateway from before the column existed, so it counts as old. A
// record the machine lists in running is never deleted: its machine still
// runs that worker, even if the worker is offline for a moment (a daemon
// restart). It returns how many records it deleted.
func (s *Store) CleanWorkers(nodeID string, age time.Duration, running []string) (int, error) {
	if age <= 0 {
		return 0, nil
	}
	cut := s.now().Add(-age).UnixNano()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// Replace this node's retained set, including releases of deleted branches.
	if _, err := tx.Exec(`UPDATE sessions SET worker_retained=0 WHERE node_id=? AND worker_retained<>0`, nodeID); err != nil {
		return 0, err
	}
	for _, id := range running {
		if _, err := tx.Exec(`UPDATE sessions SET worker_retained=1 WHERE node_id=? AND id=? AND worker<>''`, nodeID, id); err != nil {
			return 0, err
		}
	}
	rows, err := tx.Query(`SELECT id FROM sessions WHERE archived_at=0 AND pinned_at=0 AND node_id = ? AND online = 0 AND worker != ''
		AND (worker_started = 0 OR worker_started < ?)`, nodeID, cut)
	if err != nil {
		return 0, err
	}
	keep := map[string]bool{}
	for _, id := range running {
		keep[id] = true
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		if !keep[id] {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range ids {
		if _, err := tx.Exec(`DELETE FROM sessions WHERE id = ?`, id); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if len(ids) > 0 {
		s.logf("worker.cleaned", "node", nodeID, "workers", len(ids))
	}
	return len(ids), nil
}

// CleanWorktreeSessions deletes the offline sessions of one node whose working
// folder is inside dir (the folder where that node's daemon creates worker
// worktrees) and that are not worker records. They are ghosts: a user's own
// service once registered a worker's session as an ordinary one. Rows of
// other nodes, worker records and sessions elsewhere are never touched.
func (s *Store) CleanWorktreeSessions(nodeID, dir string) (int, error) {
	dir = strings.TrimRight(dir, "/")
	if !strings.HasPrefix(dir, "/") || dir == "" {
		return 0, nil
	}
	prefix := dir + "/"
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT id FROM sessions WHERE archived_at=0 AND pinned_at=0 AND owner_used_at < ? AND node_id = ? AND online = 0 AND worker = ''
		AND substr(cwd, 1, ?) = ?`, s.now().Add(-7*24*time.Hour).UnixNano(), nodeID, len(prefix), prefix)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	before, err := mergerRegistrations(tx)
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		if _, err := tx.Exec(`DELETE FROM sessions WHERE id = ?`, id); err != nil {
			return 0, err
		}
	}
	changed, err := bumpRemovedMerger(tx, before)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if changed {
		s.settingsNotify()
	}
	return len(ids), nil
}

func (s *Store) SetNodeOffline(nodeID string) error {
	_, err := s.db.Exec(`UPDATE sessions SET online = 0,
		status = CASE WHEN worker<>'' AND worker_run_active=0 THEN 'ended' ELSE status END,
		last_seen = ? WHERE node_id = ? AND online = 1`, s.now().UnixNano(), nodeID)
	// A machine going offline can leave an agent's lead to another session.
	return s.bindingWrote(true, err)
}

// Announce stores what an agent says about itself: its current task, and
// optionally a project and capability tags. Empty fields keep what is stored,
// so announcing a new task does not erase the rest. The name is not announce's
// to set: only the owner renames a session (decision 0033). The function is
// not taken from the agent either: it comes from the project's AGENTS.md (see
// RepoInfo.Description), so a "function" in the request is ignored.
func (s *Store) Announce(nodeID string, p protocol.ProfileAnnounce) (protocol.Profile, error) {
	owner, err := s.SessionNode(p.SessionID)
	if err != nil {
		return protocol.Profile{}, err
	}
	if owner != nodeID {
		return protocol.Profile{}, reject("unknown session %q", p.SessionID)
	}
	p.Task = strings.TrimSpace(p.Task)
	p.Expertise = protocol.CleanExpertise(p.Expertise)
	caps := "[]"
	if p.Capabilities != nil {
		b, _ := json.Marshal(p.Capabilities)
		caps = string(b)
	}
	now := s.now().UnixNano()
	taskStarted := int64(0)
	if p.Task != "" {
		taskStarted = now
	}
	// The time of the session's earlier announce, for the asks it left open.
	var previousAnnounce int64
	if err := s.db.QueryRow(`SELECT announced_at FROM sessions WHERE id=?`, p.SessionID).Scan(&previousAnnounce); err != nil && err != sql.ErrNoRows {
		return protocol.Profile{}, err
	}
	_, err = s.db.Exec(`UPDATE sessions SET
		announced_project=CASE WHEN ?='' THEN announced_project ELSE ? END,
		capabilities=CASE WHEN ? THEN capabilities ELSE ? END,
		task_started=CASE WHEN ?='' OR task=? THEN task_started ELSE ? END,
		task=CASE WHEN ?='' THEN task ELSE ? END,
		expertise=CASE WHEN ?='' THEN expertise ELSE ? END,
		announced_at=? WHERE id=?`,
		p.Project, p.Project, p.Capabilities == nil, caps, p.Task, p.Task, taskStarted, p.Task, p.Task, p.Expertise, p.Expertise, now, p.SessionID)
	if err != nil {
		return protocol.Profile{}, err
	}
	if err := s.answerCheck(p.SessionID, p.Task, p.Waiting); err != nil {
		return protocol.Profile{}, err
	}
	if err := s.recordCheckAnnounce(p.SessionID, p.Waiting); err != nil {
		return protocol.Profile{}, err
	}
	if err := s.loopAnnounce(p.SessionID, p.Task); err != nil {
		return protocol.Profile{}, err
	}
	a, ok, err := s.Agent(p.SessionID)
	if err != nil || !ok {
		return protocol.Profile{}, err
	}
	return a.Profile, nil
}

// agentSelectTemplate is the select of an agent row. The live session count
// is read two ways, with the same value:
//   - agentSelect has a subquery for each, which runs for that row. It suits
//     one session or a few.
//   - agentListSelect reads each from a join on a table that is worked out
//     once for the whole query. It suits the list of every session, where the
//     subqueries ran once per row.
var agentSelectTemplate = `SELECT s.id, s.node_id, COALESCE(n.hostname, '-'), s.harness, s.cwd, s.native_id, s.status,
	CASE WHEN s.harness='bot' THEN EXISTS(SELECT 1 FROM apps a WHERE a.id=s.node_id AND a.kind='bot' AND a.revoked_at IS NULL) ELSE s.online END, s.last_seen, s.last_active,
	s.name, s.repo_description, s.announced_project,
	s.capabilities, s.task,
	s.repo_root, s.repo_project, s.repo_remote, s.repo_branch, s.repo_worktree, s.mode, s.model, s.pid, s.worker, s.repo_description,
	s.peer_trust, s.expertise, s.title, s.created_at, s.tools_version, s.tools_old, s.waiting, COALESCE((SELECT NULLIF(r.display_name,r.id) FROM repos r WHERE r.id=COALESCE(NULLIF(s.repo_project,''),s.announced_project)),''),
	CASE WHEN ` + registeredMergerSQL("s") + ` THEN 'merger' ELSE '' END,
 s.task_started,
 COALESCE((SELECT json_object('run_id',wa.run_id,'session_id',wa.session_id,'started_at',wa.started_at,
 'assessed_at',wa.assessed_at,'reasoning',wa.reasoning,'scope',wa.scope,'coupling',wa.coupling,
 'uncertainty',wa.uncertainty,'verification',wa.verification,'risk',wa.risk,'d',wa.d,
 'label',wa.label,'bottleneck',wa.bottleneck,'confidence',wa.confidence,'rules_version',wa.rules_version,
 'judge_harness',wa.judge_harness,'judge_model',wa.judge_model,'reasons',json(wa.reasons),
 'picker_label',wa.picker_label,'picker_note',wa.picker_note,'error',wa.error) FROM worker_assessments wa
 WHERE wa.session_id=s.id ORDER BY wa.started_at DESC, wa.rowid DESC LIMIT 1),''),
 COALESCE(s.repo_id,''), COALESCE(s.agent_id,''), COALESCE((SELECT display_name FROM agents WHERE id=s.agent_id),''),
  '',
 COALESCE((SELECT a.lead_session FROM agents a WHERE a.id=s.agent_id)=s.id AND s.agent_id=(` + repoTopAgentOfSQL("s.repo_id") + `) AND NOT ` + mergerAgentSQL("s") + ` AND s.replaced_by='' AND s.archived_at=0,0),
	EXISTS(SELECT 1 FROM repos rp WHERE rp.id=s.repo_id AND rp.lead_agent_id=s.agent_id AND (SELECT a.lead_session FROM agents a WHERE a.id=s.agent_id)=s.id AND s.replaced_by='' AND s.archived_at=0),
 @COUNT@
 s.owner_used_at, s.owner_uses, s.pinned_at, s.idle_compacted_at, s.last_compacted_reason,
 @STALL@
 @HELD@
 @INSESSION@
 s.limited_until, s.limited_reason, s.turn_error, s.turn_error_at, s.replaced_by, s.busy_since, s.requested_model, s.warning
	FROM sessions s LEFT JOIN nodes n ON n.id = s.node_id@JOINS@`

// agentListTables are the tables agentListSelect and its joins read, with the
// piChildSQL filter. Keep it equal to those queries (see readThrough).
var agentListTables = []string{"sessions", "nodes.id", "nodes.hostname", "apps",
	"worker_assessments", "agents", "node_scopes", "repos", "setting_values",
	"messages", "gateway_state"}

const (
	// agentRepoCountWhere is what makes a session count toward its Repo's
	// live session count. x is the session.
	agentRepoCountWhere = `x.online=1 AND x.archived_at=0 AND x.replaced_by='' AND x.worker='' AND x.harness NOT IN ('owner','cto','bot') AND x.id<>COALESCE((SELECT value FROM gateway_state WHERE key='cto_session'),'') AND NOT EXISTS(SELECT 1 FROM repos pm WHERE pm.merger_session=x.id)`

	agentListJoins = `
	LEFT JOIN (SELECT x.repo_id AS repo_id, COUNT(*) AS n FROM sessions x WHERE ` + agentRepoCountWhere + ` GROUP BY x.repo_id) rc ON rc.repo_id=s.repo_id`
)

var (
	agentSelect = strings.NewReplacer(
		"@COUNT@", `(SELECT COUNT(*) FROM sessions x WHERE x.repo_id=s.repo_id AND `+agentRepoCountWhere+`),`,
		"@STALL@", `s.stalled_since,`,
		"@HELD@", `COALESCE((SELECT COUNT(*) FROM messages mw WHERE mw.recipient=s.id AND mw.state='stored' AND mw.batch_id=''),0),`,
		"@INSESSION@", `COALESCE((SELECT COUNT(*) FROM messages mw WHERE mw.recipient=s.id AND mw.state='dispatched' AND mw.batch_id=''),0),`,
		"@JOINS@", "").Replace(agentSelectTemplate)
	agentListSelect = strings.NewReplacer(
		"@COUNT@", `COALESCE(rc.n,0),`,
		"@STALL@", `s.stalled_since,`,
		"@HELD@", `COALESCE((SELECT COUNT(*) FROM messages mw WHERE mw.recipient=s.id AND mw.state='stored' AND mw.batch_id=''),0),`,
		"@INSESSION@", `COALESCE((SELECT COUNT(*) FROM messages mw WHERE mw.recipient=s.id AND mw.state='dispatched' AND mw.batch_id=''),0),`,
		"@JOINS@", agentListJoins).Replace(agentSelectTemplate)
)

func scanAgent(sc interface{ Scan(...any) error }) (protocol.AgentView, error) {
	var a protocol.AgentView
	var online int
	var lastSeen, lastActive, created int64
	var caps, worker, assessment string
	var trust int
	var waiting string
	var toolsOld int
	err := sc.Scan(&a.SessionID, &a.NodeID, &a.Hostname, &a.Harness, &a.Cwd, &a.NativeID, &a.Status, &online, &lastSeen, &lastActive,
		&a.Profile.Name, &a.Profile.Function, &a.Profile.Project, &caps, &a.Profile.Task,
		&a.Repo.Root, &a.Repo.Project, &a.Repo.Remote, &a.Repo.Branch, &a.Repo.Worktree, &a.Mode, &a.Model, &a.PID, &worker, &a.Repo.Description,
		&trust, &a.Profile.Expertise, &a.Title, &created, &a.ToolsVersion, &toolsOld, &waiting, &a.ProjectDisplayName,
		&a.Type, &a.TaskStarted, &assessment, &a.RepoContext, &a.AgentID, &a.AgentName, &a.ReportsTo, &a.RepoLead, &a.RepoLeadExplicit, &a.RepoAgentCount, &a.OwnerUsedAt, &a.OwnerUses, &a.PinnedAt, &a.LastCompactedAt, &a.LastCompactedReason, &a.StalledSince, &a.GatewayHeld, &a.InSession, &a.LimitedUntil, &a.LimitedReason, &a.TurnError, &a.TurnErrorAt, &a.ReplacedBy, &a.BusySince, &a.RequestedModel, &a.Warning)
	if err != nil {
		return a, err
	}
	a.ToolsOld = toolsOld != 0
	if waiting != "" {
		var w protocol.Waiting
		if json.Unmarshal([]byte(waiting), &w) == nil {
			a.Waiting = protocol.CleanWaiting(&w)
		}
	}
	a.PeerTrust = trust != 0
	if worker != "" {
		var w protocol.WorkerInfo
		if json.Unmarshal([]byte(worker), &w) == nil {
			a.Worker = &w
			if a.RequestedModel == "" {
				// A worker's start model travels in its worker record.
				a.RequestedModel = w.Model
			}
			if assessment != "" {
				var v protocol.WorkerAssessment
				if json.Unmarshal([]byte(assessment), &v) == nil {
					a.Worker.Assessment = &v
				}
			}
		}
	}
	a.Type = protocol.SessionType(a.Harness, a.Worker, a.Type)
	a.Online = online == 1
	a.LastSeen = lastSeen / int64(time.Second)
	a.LastActive = lastActive / int64(time.Second)
	a.OwnerUsedAt /= int64(time.Second)
	a.PinnedAt /= int64(time.Second)
	a.TaskStarted = a.TaskStarted / int64(time.Second)
	a.FirstSeen = created / int64(time.Second)
	if json.Unmarshal([]byte(caps), &a.Profile.Capabilities) != nil || a.Profile.Capabilities == nil {
		a.Profile.Capabilities = []string{}
	}
	return a, nil
}

// agentOneTables are the tables Agent reads, through every function it calls:
// the agent row (agentListTables), its charter and its loop.
// The long view reads the graph, which carries each project's bar.
// Keep it equal to those queries (see readThrough).
var agentOneTables = tableUnion(agentListTables, agentViewTables, shortAgentChartersTables, loopTables)

type agentOne struct {
	a  protocol.AgentView
	ok bool
}

// Agent returns one agent view. The read is kept until one of agentOneTables is
// written, and never past the second it was read in (the owner use decays with
// the clock). Each caller gets a copy.
func (s *Store) Agent(sessionID string) (protocol.AgentView, bool, error) {
	v, err := s.readThrough("agent|"+sessionID, agentOneTables, true, func() (any, error) {
		a, ok, err := s.agentRead(sessionID)
		return agentOne{a, ok}, err
	})
	if err != nil {
		return protocol.AgentView{}, false, err
	}
	one := v.(agentOne)
	return copyOf(one.a), one.ok, nil
}

func (s *Store) agentRead(sessionID string) (protocol.AgentView, bool, error) {
	a, ok, err := s.agentBase(sessionID)
	if err != nil || !ok {
		return a, false, err
	}
	one := []protocol.AgentView{a}
	in, err := s.agentViewInputs()
	if err != nil {
		return a, false, err
	}
	if err := s.applyAgentChartersWith(one, false, in); err != nil {
		return a, false, err
	}
	if err := s.applyLoops(one); err != nil {
		return a, false, err
	}
	return one[0], true, nil
}

// agentBase reads one agent row without charter or rules, with the parent the
// org tree computes for its Agent, so its row says what the same row in the
// list says. Callers that need only the stored fields use agentStored.
func (s *Store) agentBase(sessionID string) (protocol.AgentView, bool, error) {
	a, ok, err := s.agentStored(sessionID)
	if err != nil || !ok {
		return a, ok, err
	}
	rows := []protocol.AgentView{a}
	if err := fillPlacement(s.db, rows); err != nil {
		return a, false, err
	}
	return rows[0], true, nil
}

// agentStored reads one agent row without charter, rules or the computed
// parent. A caller that needs only the stored fields (node, online, worker,
// name) uses it so it does not compute the org tree.
func (s *Store) agentStored(sessionID string) (protocol.AgentView, bool, error) {
	a, err := scanAgent(s.db.QueryRow(agentSelect+` WHERE s.archived_at=0 AND s.id = ? AND (n.id IS NOT NULL OR s.harness='bot')`, sessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return a, false, nil
	}
	if err != nil {
		return a, false, err
	}
	s.botOnline(&a)
	a.OwnerUses = decayOwnerUses(a.OwnerUses, a.OwnerUsedAt, s.now().Unix())
	return a, true, nil
}

// workerForContinue looks up workers even when their sessions are archived.
func (s *Store) workerForContinue(ref, owner string) (protocol.AgentView, bool, error) {
	a, err := scanAgent(s.db.QueryRow(agentSelect+` WHERE s.worker<>'' AND (s.id=? OR (json_extract(s.worker, '$.id')=? AND json_extract(s.worker, '$.owner')=?)) AND n.id IS NOT NULL ORDER BY (s.id=?) DESC LIMIT 1`, ref, ref, owner, ref))
	if errors.Is(err, sql.ErrNoRows) {
		return a, false, nil
	}
	if err != nil {
		return a, false, err
	}
	return a, true, nil
}

// agentsTables are the tables agentsRead reads, through every function it
// calls: the agent rows (agentListTables), the charter of each agent, its
// public charter, its pending requests and its loop. Keep it equal to those
// queries (see readThrough).
var agentsTables = tableUnion(agentListTables, agentViewTables, shortAgentChartersTables, pendingTables, loopTables, []string{"node_scopes"})

// Agents lists the agent views that match f.
//
// The read is kept until one of agentsTables is written, but never past the
// second it was read in: the view holds windows and decays that depend on the
// time. Each caller gets a copy.
func (s *Store) Agents(f protocol.QueryAgents) ([]protocol.AgentView, error) {
	// Lite trims the reply, not the read, so both share one kept read.
	cacheFilter := f
	cacheFilter.Lite = false
	key, err := json.Marshal(cacheFilter)
	if err != nil {
		return s.agentsRead(f)
	}
	v, err := s.readThrough("agents|"+string(key), agentsTables, true, func() (any, error) { return s.agentsRead(f) })
	if err != nil {
		return nil, err
	}
	return copyOf(v.([]protocol.AgentView)), nil
}

func (s *Store) agentsRead(f protocol.QueryAgents) ([]protocol.AgentView, error) {
	out, err := s.agentsBase(f)
	if err != nil {
		return nil, err
	}
	if err := s.applyAgentCharters(out, true); err != nil {
		return nil, err
	}
	if err := s.applyPending(out); err != nil {
		return nil, err
	}
	if err := s.applyAgentScopes(out); err != nil {
		return nil, err
	}
	if err := s.applyLoops(out); err != nil {
		return nil, err
	}
	return out, nil
}

// agentsBase is Agents without charters and pending requests. A
// caller that reads only the stored fields (id, node, harness, model, worker)
// uses it, so it does not build the graph and the settings snapshot.
func (s *Store) agentsBase(f protocol.QueryAgents) ([]protocol.AgentView, error) {
	return s.agentsBaseWith(agentListSelect, f)
}

// agentsBaseWith is agentsBase with the select it reads the rows with.
func (s *Store) agentsBaseWith(selectSQL string, f protocol.QueryAgents) ([]protocol.AgentView, error) {
	var owners []string
	if f.WorkersOwnedBy != "" {
		owners = []string{f.WorkersOwnedBy}
	}
	return s.agentsBaseOwned(selectSQL, f, owners)
}

// agentsBaseOwned is agentsBaseWith for the workers of several owners: with
// owners, it keeps each owner's own row and the workers they started that are
// running or ended in the last two minutes.
func (s *Store) agentsBaseOwned(selectSQL string, f protocol.QueryAgents, owners []string) ([]protocol.AgentView, error) {
	// The harness filter is applied here too, so the select list (a dozen
	// subqueries per row) is only worked out for the sessions that stay.
	where, args := ``, []any{}
	if f.Harness != "" {
		where, args = ` AND s.harness=?`, append(args, f.Harness)
	}
	// These two keep the rows that the filters below would drop from being
	// built. A bot's online state is computed from its last request (see
	// botOnline), so the column does not decide it.
	if f.OnlineOnly {
		where += ` AND (s.online=1 OR s.harness='bot')`
	}
	if !f.IncludeOwners && f.Harness != protocol.OwnerHarness {
		where += ` AND s.harness<>'owner'`
	}
	if len(owners) > 0 {
		// s.worker is empty for a session that is not a worker, and
		// json_extract fails on an empty string, so the CASE guards it.
		// A panel shows the running workers and the ones that ended in
		// the last two minutes (workersView), so leave the older ended
		// workers in the store: a session that has started dozens of
		// them made every poll tens of KB for rows nobody sees.
		marks := strings.TrimSuffix(strings.Repeat("?,", len(owners)), ",")
		where += ` AND (s.id IN (` + marks + `) OR (CASE WHEN s.worker<>'' THEN json_extract(s.worker,'$.owner') END IN (` + marks + `) AND (s.online=1 OR (s.status='ended' AND s.last_seen>=?))))`
		for i := 0; i < 2; i++ {
			for _, o := range owners {
				args = append(args, o)
			}
		}
		args = append(args, s.now().Add(-protocol.RecentWorkerWindow).UnixNano())
	}
	rows, err := s.db.Query(selectSQL+` WHERE s.archived_at=0 AND (n.id IS NOT NULL OR s.harness='bot') AND NOT (`+piChildSQL+`)`+where+` ORDER BY s.last_seen DESC, s.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []protocol.AgentView{}
	text := strings.ToLower(f.Text)
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		s.botOnline(&a)
		a.OwnerUses = decayOwnerUses(a.OwnerUses, a.OwnerUsedAt, s.now().Unix())
		if f.OnlineOnly && !a.Online {
			continue
		}
		if protocol.IsOwner(a.Harness) && !f.IncludeOwners && f.Harness != protocol.OwnerHarness {
			continue
		}
		if f.Harness != "" && a.Harness != f.Harness {
			continue
		}
		if f.Project != "" && !strings.EqualFold(a.Profile.Project, f.Project) && !strings.EqualFold(a.Repo.Project, f.Project) {
			continue
		}
		if f.Capability != "" {
			found := false
			for _, c := range a.Profile.Capabilities {
				if strings.EqualFold(c, f.Capability) {
					found = true
				}
			}
			if !found {
				continue
			}
		}
		if text != "" {
			hay := strings.ToLower(strings.Join(append([]string{a.Profile.Name, a.Profile.Function,
				a.Profile.Project, a.Profile.Task, a.Profile.Expertise, a.Cwd, a.Hostname, a.Repo.Project, a.Repo.Branch, a.Repo.Remote}, a.Profile.Capabilities...), " "))
			if !strings.Contains(hay, text) {
				continue
			}
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) > 0 {
		if err := fillPlacement(s.db, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ---- messages ----

const msgSelect = `SELECT m.id, m.conversation_id, m.parent_id, m.sender, m.recipient, m.type, m.body, m.hop,
	m.idem_key, m.created_at, m.expires_at, m.state, COALESCE((SELECT d.detail FROM deliveries d WHERE d.message_id=m.id AND d.state=m.state ORDER BY d.rowid DESC LIMIT 1),'') || COALESCE((SELECT ' (retry ' || attempts || ' scheduled)' FROM delivery_retries WHERE message_id=m.id AND m.state='failed'),''),
	COALESCE(s.name,''), COALESCE(s.harness, ''), COALESCE(s.worker, '') != '', m.sender_cto, m.owner_approved, m.approval_note,
	m.files, m.worker_task,
	m.urgent, m.held_for_busy, m.batch_json, m.batch_id
	FROM messages m LEFT JOIN sessions s ON s.id = m.sender`

func scanMessage(sc interface{ Scan(...any) error }) (protocol.Message, error) {
	var m protocol.Message
	var created, expires int64
	var files, batchJSON string
	var workerTask sql.NullBool
	err := sc.Scan(&m.ID, &m.ConversationID, &m.ParentID, &m.From, &m.To, &m.Type, &m.Body, &m.Hop,
		&m.IdempotencyKey, &created, &expires, &m.State, &m.DeliveryDetail, &m.FromName, &m.FromHarness, &m.FromWorker, &m.FromCTO, &m.OwnerApproved, &m.ApprovalNote, &files, &workerTask,
		&m.Urgent, &m.HeldForBusy, &batchJSON, &m.BatchCarrier)
	if workerTask.Valid {
		m.WorkerTask = &workerTask.Bool
	}
	if err == nil && files != "" {
		if jerr := json.Unmarshal([]byte(files), &m.Files); jerr != nil {
			err = fmt.Errorf("message %s: stored files: %w", m.ID, jerr)
		}
	}
	if err == nil && batchJSON != "" {
		if jerr := json.Unmarshal([]byte(batchJSON), &m.Batch); jerr != nil {
			err = fmt.Errorf("message %s: stored batch: %w", m.ID, jerr)
		}
	}
	if m.FromCTO {
		m.FromHarness = "cto"
	}
	if m.From == "agent-net" {
		m.FromName, m.FromHarness = "agent-net", "agent-net"
	}
	m.CreatedAt = time.Unix(0, created).UTC()
	m.ExpiresAt = time.Unix(0, expires).UTC()
	return m, err
}

type queryer interface {
	QueryRow(string, ...any) *sql.Row
}

func (s *Store) message(q queryer, where string, args ...any) (protocol.Message, bool, error) {
	m, err := scanMessage(q.QueryRow(msgSelect+" WHERE "+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return m, false, nil
	}
	return m, err == nil, err
}

func (s *Store) Message(id string) (protocol.Message, bool, error) {
	return s.message(s.db, "m.id = ?", id)
}

func (s *Store) allow(sender string) bool {
	s.bucketMu.Lock()
	defer s.bucketMu.Unlock()
	now := s.now()
	b := s.buckets[sender]
	if b == nil {
		b = &bucket{tokens: protocol.RatePerMinute, last: now}
		s.buckets[sender] = b
	}
	b.tokens += now.Sub(b.last).Seconds() * protocol.RatePerMinute / 60
	if b.tokens > protocol.RatePerMinute {
		b.tokens = protocol.RatePerMinute
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// StoreMessage applies every rule and commits the message. created is false
// when the idempotency key was seen before and the first message is returned.
func (s *Store) StoreMessage(p protocol.MsgSend) (protocol.Message, bool, error) {
	return s.storeMessage(p, nil, nil)
}

// StoreLeadMessage applies lead routing only to user-originated message sends.
func (s *Store) StoreLeadMessage(p protocol.MsgSend) (protocol.Message, bool, string, error) {
	var route string
	m, created, err := s.storeMessage(p, &route, nil)
	return m, created, route, err
}

func (s *Store) validateMessageOwnerWords(p protocol.MsgSend) (string, error) {
	var approvalNote string
	if p.OwnerWords != "" {
		if p.FromCTO || p.OwnerApproved {
			return "", reject("owner_words cannot be combined with owner authority")
		}
		if p.Ack || p.Type == protocol.TypeAck {
			return "", reject("owner_words cannot be used with ack")
		}
		var harness, worker string
		if err := s.db.QueryRow(`SELECT harness,worker FROM sessions WHERE id=?`, p.Sender).Scan(&harness, &worker); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return "", reject("unknown sender session %q", p.Sender)
			}
			return "", err
		}
		if harness == "bot" || worker != "" {
			return "", reject("owner_words is not available to workers or bots")
		}
		var err error
		approvalNote, err = s.messageOwnerNote(p.Sender, p.OwnerWords)
		if err != nil {
			return "", err
		}
	}
	return approvalNote, nil
}

func (s *Store) storeMessage(p protocol.MsgSend, route *string, verified *string) (msg protocol.Message, created bool, err error) {
	if verified == nil && p.OwnerWords != "" && p.IdempotencyKey != "" {
		first, ok, err := s.message(s.db, "m.sender = ? AND m.idem_key = ?", p.Sender, p.IdempotencyKey)
		if err != nil {
			return msg, false, err
		}
		if ok {
			if route != nil && first.To != p.Recipient && strings.HasPrefix(first.Body, "Redirected to ") {
				*route, _, _ = strings.Cut(first.Body, "\n")
			}
			return first, false, nil
		}
	}
	var approvalNote string
	if verified != nil {
		approvalNote = *verified
	} else if approvalNote, err = s.validateMessageOwnerWords(p); err != nil {
		return msg, false, err
	}
	if p.Ack {
		if p.ParentID == "" {
			return msg, false, reject("ack needs the message_id of the request")
		}
		p.Type = protocol.TypeAck
	} else if p.Type == protocol.TypeAck {
		return msg, false, reject("message_type ack needs ack: true")
	}
	if len(p.Body) > protocol.MaxBodyBytes {
		return msg, false, reject("body is %d bytes, the limit is %d", len(p.Body), protocol.MaxBodyBytes)
	}
	if p.Sender == "agent-net" {
		return msg, false, reject("agent-net sender is reserved")
	}
	if strings.TrimSpace(p.Body) == "" && !p.Ack {
		return msg, false, reject("body is empty")
	}
	if p.Sender == p.Recipient {
		return msg, false, reject("cannot send a message to yourself")
	}
	if err := protocol.ValidateFiles(p.Files); err != nil {
		return msg, false, reject("files: %v", err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return msg, false, err
	}
	defer tx.Rollback()

	if p.IdempotencyKey == "" {
		p.IdempotencyKey = protocol.NewID("k")
	}
	if first, ok, err := s.message(tx, "m.sender = ? AND m.idem_key = ?", p.Sender, p.IdempotencyKey); err != nil {
		return msg, false, err
	} else if ok {
		if route != nil && first.To != p.Recipient && strings.HasPrefix(first.Body, "Redirected to ") {
			*route, _, _ = strings.Cut(first.Body, "\n")
		}
		return first, false, nil
	}
	var senderHarness string
	err = tx.QueryRow(`SELECT harness FROM sessions WHERE id = ?`, p.Sender).Scan(&senderHarness)
	if errors.Is(err, sql.ErrNoRows) {
		return msg, false, reject("unknown sender session %q", p.Sender)
	}
	if err != nil {
		return msg, false, err
	}
	var ctoID string
	err = tx.QueryRow(`SELECT COALESCE((SELECT value FROM gateway_state WHERE key = 'cto_session'), '')`).Scan(&ctoID)
	if err != nil {
		return msg, false, err
	}
	if p.FromCTO {
		if ctoID != p.Sender {
			return msg, false, reject("CTO sender requires the registered CTO session")
		}
	} else if p.OwnerApproved {
		return msg, false, reject("owner approval requires the CTO session")
	}
	ownerOrCTO := p.FromCTO || senderHarness == protocol.OwnerHarness || (ctoID != "" && p.Sender == ctoID)
	// A role address names the session pinned for the role (role_address.go).
	roleAddress := ""
	if id, isRole, err := resolveRoleAddress(tx, p.Recipient); err != nil {
		return msg, false, err
	} else if isRole {
		roleAddress, p.Recipient = p.Recipient, id
	}
	// A message to a replaced session goes to the session that replaced it. A
	// worker's daemon, for one, keeps the caller ID it started with.
	requested := p.Recipient
	live := p.Recipient
	// agent-net has no session row. It takes only replies and acks to its own
	// notices, which the parent check below confirms.
	if p.Recipient != agentNetSender {
		var ok bool
		live, ok, err = liveSession(tx, p.Recipient)
		if err != nil {
			return msg, false, err
		}
		if !ok {
			return msg, false, reject("unknown recipient session %q", p.Recipient)
		}
	} else if p.ParentID == "" {
		return msg, false, reject("agent-net takes only replies to its own notices")
	}
	p.Recipient = live
	if p.Sender == p.Recipient {
		return msg, false, reject("cannot send a message to yourself")
	}
	// Initial worker briefs must not revive or reach a worker that has ended.
	// Check in the message transaction: worker.stopped can record the run
	// before its separate session-offline update reaches the database.
	workerTask, err := workerTaskForSend(tx, p)
	if err != nil {
		return msg, false, err
	}
	if workerTask {
		var stopped int
		err := tx.QueryRow(`SELECT COUNT(*) FROM sessions s WHERE s.id=? AND s.worker<>''
			AND (s.online=0 OR s.worker_run_active=0)`, p.Recipient).Scan(&stopped)
		if err != nil {
			return msg, false, err
		}
		if stopped != 0 {
			return msg, false, reject("worker %s is offline or has ended; its task cannot be sent", p.Recipient)
		}
	}
	if !s.allow(p.Sender) {
		return msg, false, reject("rate limit: at most %d messages per minute per session", protocol.RatePerMinute)
	}

	now := s.now()
	m := protocol.Message{
		ID: protocol.NewID("m"), From: p.Sender, To: p.Recipient, Type: p.Type, Body: p.Body,
		IdempotencyKey: p.IdempotencyKey, CreatedAt: now.UTC(), ExpiresAt: now.Add(protocol.DefaultTTL).UTC(),
		State: protocol.StateStored, FromCTO: p.FromCTO, OwnerApproved: p.OwnerApproved && p.FromCTO, WorkerTask: &workerTask,
		Urgent:       p.Urgent,
		ApprovalNote: approvalNote,
	}
	if p.Ack || m.To == agentNetSender {
		// An ack is history only: it is never queued for delivery. A reply to
		// agent-net has no session to deliver to, so it is history too.
		m.State = protocol.StateAcknowledged
	}
	threaded := false
	var parent protocol.Message
	if p.ParentID != "" {
		var ok bool
		parent, ok, err = s.message(tx, "m.id = ?", p.ParentID)
		if err != nil {
			return msg, false, err
		}
		if !ok {
			return msg, false, reject("unknown parent message %q", p.ParentID)
		}
		automaticTaskNotice := false
		if p.WorkerNotice && parent.From == agentNetSender && protocol.IsWorkerTask(parent) && parent.To == p.Sender {
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions WHERE id=? AND json_valid(worker) AND json_extract(worker,'$.owner')=?)`, p.Sender, p.Recipient).Scan(&automaticTaskNotice); err != nil {
				return msg, false, err
			}
		}
		if parent.To != p.Sender || (parent.From != p.Recipient && parent.From != requested && !automaticTaskNotice) {
			return msg, false, reject("a reply must come from the parent's recipient and go to its sender")
		}
		// agent-net's notices are notifications, and an ack can close those too.
		if p.Ack && parent.Type != protocol.TypeRequest && parent.From != agentNetSender {
			return msg, false, reject("%s is a %s, not a request: ack needs a request.", parent.ID, parent.Type)
		}
		m.ParentID = parent.ID
		m.ConversationID = parent.ConversationID
		m.Hop = parent.Hop + 1
		if m.Type == "" {
			m.Type = protocol.TypeReply
		}
	} else if p.ConversationID != "" {
		var senderHarness string
		if err := tx.QueryRow(`SELECT harness FROM sessions WHERE id=?`, p.Sender).Scan(&senderHarness); err != nil {
			return msg, false, err
		}
		if senderHarness == protocol.OwnerHarness {
			// The owner writes in a conversation of the web console. The
			// conversation must exist and the recipient must be one of its
			// sides; the owner need not be a side. It is a reply with no parent.
			var hop sql.NullInt64
			var sides int
			if err := tx.QueryRow(`SELECT MAX(hop), COUNT(CASE WHEN sender=?1 OR recipient=?1 THEN 1 END) FROM messages WHERE conversation_id=?2`,
				p.Recipient, p.ConversationID).Scan(&hop, &sides); err != nil {
				return msg, false, err
			}
			if !hop.Valid {
				return msg, false, reject("unknown conversation %q", p.ConversationID)
			}
			if sides == 0 {
				return msg, false, reject("session %q is not part of conversation %q", p.Recipient, p.ConversationID)
			}
			m.ConversationID = p.ConversationID
			m.Hop = int(hop.Int64) + 1
			m.Type = protocol.TypeReply
			threaded = true
		} else {
			// Threaded into a conversation without a parent (W4.4): only by a
			// session that the recipient wrote to in that conversation.
			var hop sql.NullInt64
			if err := tx.QueryRow(`SELECT MAX(hop) FROM messages WHERE conversation_id=? AND sender=? AND recipient=?`,
				p.ConversationID, p.Recipient, p.Sender).Scan(&hop); err != nil {
				return msg, false, err
			}
			if !hop.Valid {
				return msg, false, reject("conversation %q has no message from the recipient to the sender", p.ConversationID)
			}
			m.ConversationID = p.ConversationID
			m.Hop = int(hop.Int64) + 1
			threaded = true
			if m.Type == "" {
				m.Type = protocol.TypeReply
			}
		}
	} else {
		m.ConversationID = protocol.NewID("c")
		if m.Type == "" {
			m.Type = protocol.TypeRequest
		}
	}
	if p.WorkerIdleNotice {
		if m.Type != protocol.TypeReply || m.ParentID == "" {
			return msg, false, reject("an idle worker notice must reply to its task")
		}
		var workerOwner string
		if err := tx.QueryRow(`SELECT COALESCE(CASE WHEN json_valid(worker) THEN json_extract(worker, '$.owner') END, '') FROM sessions WHERE id=?`, p.Sender).Scan(&workerOwner); err != nil {
			return msg, false, err
		}
		if workerOwner == "" || workerOwner != p.Recipient {
			return msg, false, reject("an idle worker notice must be sent to the worker's owner")
		}
		var latestTask string
		err := tx.QueryRow(`SELECT id FROM messages WHERE (sender=? OR (sender='agent-net' AND worker_task=1)) AND recipient=? AND type=? ORDER BY rowid DESC LIMIT 1`,
			workerOwner, p.Sender, protocol.TypeRequest).Scan(&latestTask)
		if err != nil {
			if err == sql.ErrNoRows {
				return msg, false, reject("an idle worker notice has no current task")
			}
			return msg, false, err
		}
		if m.ParentID != latestTask {
			return msg, false, reject("idle worker notice parent %q is stale; latest task is %q", m.ParentID, latestTask)
		}
	}
	switch m.Type {
	case protocol.TypeRequest, protocol.TypeReply, protocol.TypeAck, protocol.TypeNotification:
	default:
		return msg, false, reject("unknown message_type %q", m.Type)
	}
	if route != nil && p.LeadAddress != "" {
		if err = validateLeadAddress(tx, p.LeadAddress, m.To, s.now()); err != nil {
			return msg, false, err
		}
	}
	if route != nil && requested != m.To && live == m.To {
		if *route != "" {
			*route += "\n"
		}
		*route += fmt.Sprintf("Session %s was replaced by %s, so the message went to %s.", requested, live, live)
	}
	if route != nil && roleAddress != "" {
		if *route != "" {
			*route += "\n"
		}
		*route += fmt.Sprintf("%q is session %s now, so the message went to %s.", roleAddress, m.To, m.To)
	}
	if route != nil {
		note, err := limitedNote(tx, m.To, s.now())
		if err != nil {
			return msg, false, err
		}
		if note != "" {
			if *route != "" {
				*route += "\n"
			}
			*route += note
		}
	}
	// Apply this after resolving the recipient.
	// A reply remains permitted throughout a CTO-started conversation.
	if m.To == ctoID && ctoID != "" {
		var harness string
		if err = tx.QueryRow(`SELECT harness FROM sessions WHERE id=?`, m.From).Scan(&harness); err != nil {
			return msg, false, err
		}
		allowed := protocol.IsOwner(harness)
		if !allowed && p.WorkerNotice {
			var workerOwner string
			if err = tx.QueryRow(`SELECT COALESCE(CASE WHEN json_valid(worker) THEN json_extract(worker, '$.owner') END, '') FROM sessions WHERE id=?`, m.From).Scan(&workerOwner); err != nil {
				return msg, false, err
			}
			allowed = workerOwner == ctoID
		}
		if !allowed && (m.Type == protocol.TypeReply || m.Type == protocol.TypeAck) && (p.ParentID != "" || p.ConversationID != "") {
			var root string
			var rootCTO bool
			err = tx.QueryRow(`SELECT sender,sender_cto FROM messages WHERE conversation_id=? AND parent_id='' ORDER BY rowid LIMIT 1`, m.ConversationID).Scan(&root, &rootCTO)
			if err != nil && err != sql.ErrNoRows {
				return msg, false, err
			}
			// The root is the caller's own request when the CTO answers inside
			// it, so the parent shows that the CTO wrote in this thread.
			allowed = root == ctoID || rootCTO || (p.ParentID != "" && parent.From == ctoID)
		}
		// A session whose lead is the CTO may start a request. Threads stay
		// reply-only. A worker
		// notice is never such a request: only a CTO worker sends one
		// unasked, and any worker may answer in a CTO thread (above).
		if !allowed && m.Type == protocol.TypeRequest && m.ParentID == "" && !threaded && !p.WorkerNotice {
			_, allowed, err = ctoMayAskQ(tx, m.From)
			if err != nil {
				return msg, false, err
			}
		}
		if !allowed {
			// The refusal names the session's lead, as its place text does.
			if lead, err := sessionLeadQ(tx, m.From); err != nil {
				return msg, false, err
			} else if lead != "" && lead != ctoID {
				return msg, false, reject("The CTO only takes replies. Ask your lead, %s, or wait for the CTO to ask you.", sessionLabel(tx, lead))
			}
			return msg, false, reject("The CTO only takes replies. Ask your owner, or wait for the CTO to ask you.")
		}
	}
	if m.Hop > protocol.MaxHop {
		return msg, false, reject("hop limit exceeded (%d)", protocol.MaxHop)
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM messages WHERE conversation_id = ?`, m.ConversationID).Scan(&n); err != nil {
		return msg, false, err
	}
	if n >= protocol.MaxConvMessages {
		return msg, false, reject("conversation budget exceeded (%d messages)", protocol.MaxConvMessages)
	}
	// The manifest is stored on the message row; most messages have none.
	filesJSON := ""
	if len(p.Files) > 0 {
		raw, err := json.Marshal(p.Files)
		if err != nil {
			return msg, false, err
		}
		filesJSON = string(raw)
	}
	// A progress reply can give the time its work is due. The owed-reply check
	// holds its reminder until then.
	progress, progressUntil := 0, int64(0)
	if p.Progress {
		progress = 1
		if p.FollowUpAt != "" {
			due, err := protocol.ParseFollowUp(p.FollowUpAt, now)
			if err != nil {
				return msg, false, reject("%v", err)
			}
			progressUntil = due.UnixNano()
		}
	}
	// The wake decision is made here, at send time, once routing has settled
	// the recipient. A stopped session stays stopped for mail that was queued
	// before the stop, so a reconnect cannot wake it. A deliberate request from
	// the owner or the CTO lifts the stop.
	if err := clearStoppedTx(tx, m, ownerOrCTO); err != nil {
		return msg, false, err
	}
	_, err = tx.Exec(`INSERT INTO messages (id, conversation_id, parent_id, sender, recipient, type, body, hop,
		idem_key, created_at, expires_at, state, sender_cto, owner_approved, worker_task, is_order, urgent, hold_kind, hold_until, files, progress, progress_until, approval_note) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		m.ID, m.ConversationID, m.ParentID, m.From, m.To, m.Type, m.Body, m.Hop,
		m.IdempotencyKey, m.CreatedAt.UnixNano(), m.ExpiresAt.UnixNano(), m.State, m.FromCTO, m.OwnerApproved, workerTask, false, m.Urgent, "", int64(0), filesJSON, progress, progressUntil, m.ApprovalNote)
	if err != nil {
		return msg, false, err
	}

	if len(p.Files) > 0 {
		m.Files = p.Files
	}
	if m.ParentID != "" {
		if m.Type == protocol.TypeAck {
			// The ack closes the request with nothing delivered.
			if _, err := tx.Exec(`UPDATE messages SET state = ? WHERE id = ? AND state IN (?,?,?,?)`,
				protocol.StateAcknowledged, m.ParentID, protocol.StateStored, protocol.StateDispatched, protocol.StateDelivered, protocol.StateHeldBySession); err != nil {
				return msg, false, err
			}
			if _, err := tx.Exec(`DELETE FROM delivery_retries WHERE message_id=? AND EXISTS (SELECT 1 FROM messages WHERE id=? AND state=?)`,
				m.ParentID, m.ParentID, protocol.StateAcknowledged); err != nil {
				return msg, false, err
			}
		} else if !p.Progress {
			if _, err := tx.Exec(`UPDATE messages SET state = ? WHERE id = ? AND state IN (?,?,?,?)`,
				protocol.StateReplied, m.ParentID, protocol.StateStored, protocol.StateDispatched, protocol.StateDelivered, protocol.StateHeldBySession); err != nil {
				return msg, false, err
			}
			if _, err := tx.Exec(`DELETE FROM delivery_retries WHERE message_id=? AND EXISTS (SELECT 1 FROM messages WHERE id=? AND state='replied')`, m.ParentID, m.ParentID); err != nil {
				return msg, false, err
			}
		}
	}
	if m.ParentID != "" && !p.Progress {
		state := protocol.StateReplied
		if m.Type == protocol.TypeAck {
			state = protocol.StateAcknowledged
		}
		// An answer to a batch message answers every original in it. The
		// originals can have a different recipient from the carrier.
		if _, err := tx.Exec(sqlReplyBatch, state, m.ParentID); err != nil {
			return msg, false, err
		}
	}
	if threaded && (m.Type == protocol.TypeReply || m.Type == "" || m.Type == "message") && !p.Progress {
		// A reply to the conversation answers every open request there from
		// its recipient, as the reminder check already counts it.
		if _, err := tx.Exec(`UPDATE messages SET state = ? WHERE conversation_id = ? AND sender = ? AND recipient = ? AND (type = ? OR is_order = 1) AND state IN (?,?,?,?)`,
			protocol.StateReplied, m.ConversationID, m.To, m.From, protocol.TypeRequest,
			protocol.StateStored, protocol.StateDispatched, protocol.StateDelivered, protocol.StateHeldBySession); err != nil {
			return msg, false, err
		}
		if _, err := tx.Exec(`DELETE FROM delivery_retries WHERE message_id IN (SELECT id FROM messages WHERE conversation_id = ? AND sender = ? AND recipient = ? AND (type = ? OR is_order = 1) AND state = ?)`,
			m.ConversationID, m.To, m.From, protocol.TypeRequest, protocol.StateReplied); err != nil {
			return msg, false, err
		}
	}
	if _, err := tx.Exec(`UPDATE sessions SET owner_uses=MIN(1000000, (owner_uses >> MIN(30, MAX(0, (? - owner_used_at) / ?))) + 1), owner_used_at=? WHERE id=? AND EXISTS (SELECT 1 FROM sessions WHERE id=? AND harness=?)`, now.UnixNano(), int64(24*time.Hour), now.UnixNano(), m.To, m.From, protocol.OwnerHarness); err != nil {
		return msg, false, err
	}
	// A busy session that sends is making progress, whatever its harness
	// reports: an OpenCode session replied twice in a turn and was still asked
	// about as stalled (2026-11-20). An idle sender keeps its activity, so a
	// stuck delivery to it is still reported.
	if _, err := tx.Exec(`UPDATE sessions SET harness_activity=MAX(harness_activity,?) WHERE id=? AND status='busy'`, now.UnixNano(), m.From); err != nil {
		return msg, false, err
	}
	if p.Progress {
		if _, err := tx.Exec(`UPDATE sessions SET harness_activity=MAX(harness_activity,?), last_active=MAX(last_active,?) WHERE id=?`, now.UnixNano(), now.UnixNano(), m.From); err != nil {
			return msg, false, err
		}
	}
	detail := strings.TrimPrefix(pairs("type", m.Type, "to", m.To, "bytes", len(m.Body)), " ")
	if m.FromCTO {
		detail += " by=cto"
	}
	s.event(tx, "msg.stored", "", m.From, m.ID, detail)
	if err := tx.Commit(); err != nil {
		return msg, false, err
	}
	s.logMessage(m)
	out, _, err := s.Message(m.ID)
	return out, true, err
}

// party describes one end of a message for the log: id, name, harness, host.
func (s *Store) party(prefix, sessionID string) []any {
	a, ok, err := s.Agent(sessionID)
	if err != nil || !ok {
		return []any{prefix, sessionID}
	}
	return []any{prefix, sessionID, prefix + "_name", a.Profile.Name, prefix + "_harness", a.Harness, prefix + "_host", a.Hostname}
}

// logMessage writes the one line that describes a stored message. It has ids,
// type, both ends and the size of the body, and never the body.
func (s *Store) logMessage(m protocol.Message) {
	kv := []any{"msg", m.ID, "conv", m.ConversationID, "type", m.Type, "state", m.State}
	kv = append(kv, s.party("from", m.From)...)
	kv = append(kv, s.party("to", m.To)...)
	kv = append(kv, "bytes", len(m.Body))
	if busy := s.busyForSeconds(m.To, s.now().UnixNano()); busy > 0 {
		kv = append(kv, "recipient_busy_s", busy)
	}
	s.logf("msg.stored", kv...)
}

// recipientOf returns the recipient session of a message, or "".
func (s *Store) recipientOf(id string) string {
	var to string
	s.db.QueryRow(`SELECT recipient FROM messages WHERE id = ?`, id).Scan(&to)
	return to
}

// logStep writes the line for a later delivery step of a message.
func (s *Store) logStep(event, id string, extra ...any) {
	var conv, to, typ string
	s.db.QueryRow(`SELECT conversation_id, recipient, type FROM messages WHERE id = ?`, id).Scan(&conv, &to, &typ)
	kv := []any{"msg", id, "conv", conv, "type", typ, "to", to}
	if to != "" {
		var host string
		s.db.QueryRow(`SELECT n.hostname FROM sessions s JOIN nodes n ON n.id = s.node_id WHERE s.id = ?`, to).Scan(&host)
		kv = append(kv, "to_host", host)
		if busy := s.busyForSeconds(to, s.now().UnixNano()); busy > 0 {
			kv = append(kv, "recipient_busy_s", busy)
		}
	}
	s.logf(event, append(kv, extra...)...)
}

// Pending returns undelivered messages for the node's online sessions, oldest first.
func (s *Store) Pending(nodeID string, includeDispatched bool) ([]protocol.Message, error) {
	if err := s.retireObsoleteNotices(); err != nil {
		return nil, err
	}
	if _, err := s.ExpireSessionAgentStarts(); err != nil {
		return nil, err
	}
	states := `m.state = 'stored'`
	if includeDispatched {
		states = `m.state IN ('stored','dispatched')`
	}
	held, args := s.heldSQL("r")
	// The recipient list narrows the scan to this machine's live sessions
	// before any message row is read. Without it SQLite walks every stored
	// message in the file, whichever machine it is for, on each report.
	rows, err := s.db.Query(msgSelect+` JOIN sessions r ON r.id = m.recipient
		WHERE NOT `+held+` AND r.node_id = ? AND r.harness <> 'bot' AND r.online = 1 AND `+states+` AND m.expires_at > ?
		AND m.held_for_busy=0 AND m.batch_id=''
		AND m.recipient IN (SELECT id FROM sessions WHERE node_id=? AND harness<>'bot' AND online=1)
		ORDER BY m.urgent DESC, m.created_at, m.rowid`, append(args, nodeID, s.now().UnixNano(), nodeID)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []protocol.Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	filtered := out[:0]
	for _, m := range out {
		m, current, err := s.currentHandback(m)
		if err != nil {
			return nil, err
		}
		if !current {
			continue
		}
		filtered = append(filtered, m)
	}
	return filtered, nil
}

func (s *Store) MarkDispatched(id string) error {
	res, err := s.db.Exec(`UPDATE messages SET state = 'dispatched' WHERE id = ? AND state = 'stored'`, id)
	if err == nil {
		if n, _ := res.RowsAffected(); n == 1 {
			s.Event("msg.dispatched", "", s.recipientOf(id), id, "")
			s.logStep("msg.dispatched", id)
		}
	}
	return err
}

// UnmarkDispatched puts a message back to stored when the write to the node
// failed, so the next dispatch sends it again.
func (s *Store) UnmarkDispatched(id string) {
	s.db.Exec(`UPDATE messages SET state = 'stored' WHERE id = ? AND state = 'dispatched'`, id)
}

// ApplyDelivery records a daemon's report. A message that is already replied,
// expired or failed keeps its state.
func (s *Store) ApplyDelivery(id, state, detail string) error {
	_, _, err := s.ApplyDeliveryReport(id, state, detail)
	return err
}

// HoldDelivery records that Claude Code kept a delivered message for review.
// It is not delivered, and it does not open a held ask:
// the owner releases it in the Claude session, not at the gateway. A batch
// carrier carries every original with it, so the whole batch is held. A later
// delivered report is not a release and leaves the hold; ReleaseDelivery is.
func (s *Store) HoldDelivery(id, detail string) error {
	now := s.now().UnixNano()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO deliveries (message_id, state, detail, at) VALUES (?,?,?,?)`,
		id, protocol.StateHeldBySession, detail, now); err != nil {
		return err
	}
	carrier, err := batchScope(tx, id)
	if err != nil {
		return err
	}
	var res sql.Result
	if carrier {
		res, err = tx.Exec(sqlHoldCarried,
			id, protocol.StateHeldBySession)
	} else {
		res, err = tx.Exec(sqlHoldPlain,
			protocol.StateHeldBySession, id)
	}
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return reject("message is not waiting for a delivery report")
	}
	if carrier {
		_, err = tx.Exec(sqlHoldRetries, id)
	} else {
		_, err = tx.Exec(`DELETE FROM delivery_retries WHERE message_id=?`, id)
	}
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.Event("msg."+protocol.StateHeldBySession, "", s.recipientOf(id), id, detail)
	s.logStep("msg."+protocol.StateHeldBySession, id, "detail", detail)
	return nil
}

// ReleaseDelivery records that the owner released a held message in the
// Claude session. It is the only report that moves a message out of
// held_by_session; a late delivered report is a repeat, not a release. A
// released batch carrier releases every original it carries.
func (s *Store) ReleaseDelivery(id, detail string) error {
	now := s.now().UnixNano()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO deliveries (message_id, state, detail, at) VALUES (?,?,?,?)`,
		id, protocol.StateDelivered, detail, now); err != nil {
		return err
	}
	res, err := tx.Exec(`UPDATE messages SET state=? WHERE id=? AND state=?`,
		protocol.StateDelivered, id, protocol.StateHeldBySession)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return reject("message is not held by the session")
	}
	carrier, err := batchScope(tx, id)
	if err != nil {
		return err
	}
	if carrier {
		if _, err := tx.Exec(sqlReleaseCarried,
			id, protocol.StateDelivered, protocol.StateHeldBySession); err != nil {
			return err
		}
		_, err = tx.Exec(sqlReleaseRetries, id, id)
	} else {
		_, err = tx.Exec(`DELETE FROM delivery_retries WHERE message_id=?`, id)
	}
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.Event("msg."+protocol.StateDelivered, "", s.recipientOf(id), id, detail)
	s.logStep("msg."+protocol.StateDelivered, id, "detail", detail, "note", "released")
	return nil
}

// ApplyDeliveryReport is ApplyDelivery that also returns the notice to the
// sender, stored in the same transaction, when the report leaves the message
// failed for good (W4.3), or delivers a request to a session that waits for
// its user (decision 0057). The caller dispatches it.
func (s *Store) ApplyDeliveryReport(id, state, detail string) (notice protocol.Message, noticed bool, err error) {
	if state != protocol.StateDelivered && state != protocol.StateFailed && state != protocol.StateDispatched {
		return notice, false, reject("delivery state must be dispatched, delivered or failed")
	}
	now := s.now().UnixNano()
	tx, err := s.db.Begin()
	if err != nil {
		return notice, false, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO deliveries (message_id, state, detail, at) VALUES (?,?,?,?)`, id, state, detail, now); err != nil {
		return notice, false, err
	}
	// A held message moves only on ReleaseDelivery: a repeated delivered
	// report is not a release and keeps the hold.
	res, err := tx.Exec(`UPDATE messages SET state = ? WHERE id = ? AND state IN ('stored','dispatched')`, state, id)
	if err != nil {
		return notice, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return notice, false, err
	}
	if n == 1 {
		if state == protocol.StateFailed && retryableFailure(detail) {
			var attempts int
			err = tx.QueryRow(`SELECT attempts FROM delivery_retries WHERE message_id=?`, id).Scan(&attempts)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return notice, false, err
			}
			attempts++
			_, err = tx.Exec(`INSERT INTO delivery_retries(message_id,attempts,next_at) VALUES(?,?,?) ON CONFLICT(message_id) DO UPDATE SET attempts=excluded.attempts,next_at=excluded.next_at`, id, attempts, now+int64(retryDelay(attempts)))
		} else if state != protocol.StateDispatched {
			_, err = tx.Exec(`DELETE FROM delivery_retries WHERE message_id=?`, id)
		}
		if err != nil {
			return notice, false, err
		}
		// A batch message reports for every original message it carries. A
		// withdrawn original keeps its state.
		if state == protocol.StateDelivered || state == protocol.StateFailed {
			carrier, err := batchScope(tx, id)
			if err != nil {
				return notice, false, err
			}
			if carrier {
				if _, err := tx.Exec(sqlReportCarried, id, state); err != nil {
					return notice, false, err
				}
			}
		}
		// A failure that is not retried is final: tell the sender once.
		if state == protocol.StateFailed && !retryableFailure(detail) {
			if notice, noticed, err = s.failureNotice(tx, id, detail); err != nil {
				return protocol.Message{}, false, err
			}
		}
	}
	if err = tx.Commit(); err != nil {
		return protocol.Message{}, false, err
	}
	// A report that kept the state is not news for the screens: a late
	// delivered report must not turn a held message back to delivered.
	if n == 1 {
		s.Event("msg."+state, "", s.recipientOf(id), id, detail)
	}
	note := ""
	if err == nil {
		if n, _ := res.RowsAffected(); n == 0 {
			note = "state_kept" // already replied, expired or failed
		}
	}
	s.logStep("msg."+state, id, "detail", detail, "note", note)
	if noticed {
		s.logMessage(notice)
	}
	return notice, noticed, err
}

// heldExpiredDetail is what a sender reads when a message held by Claude Code
// expired without a release. Claude Code writes no entry when it drops a held
// message, so agent-net cannot claim it was seen.
const heldExpiredDetail = "held by Claude Code and never released; it expired, so it may never have been seen"

// Expire marks overdue undelivered messages expired and returns how many. A
// message held by Claude Code has no other end: if the owner never releases it,
// it expires like any other undelivered message.
func (s *Store) Expire() (int, error) {
	now := s.now().UnixNano()
	// The failed branch starts from delivery_retries, which holds only the
	// few messages waiting for a retry, so no branch scans messages.
	rows, err := s.db.Query(sqlExpireDue, now, now)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		expired, err := s.expireMessage(id, now)
		if err != nil {
			return n, err
		}
		if expired {
			n++
			s.Event("msg.expired", "", s.recipientOf(id), id, "")
			s.logStep("msg.expired", id)
		}
	}

	return n, nil
}

// CanSee tells whether a message involves a session of the node.
func (s *Store) CanSee(nodeID string, m protocol.Message) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE node_id = ? AND id IN (?,?)`, nodeID, m.From, m.To).Scan(&n)
	return n > 0, err
}

// Messages lists recent messages (newest first) that involve a session, or any
// session of the node when sessionID is empty.
func (s *Store) Messages(nodeID string, q protocol.QueryMessages) ([]protocol.Message, error) {
	messages, _, err := s.MessagesPage(nodeID, q)
	return messages, err
}

func (s *Store) MessagesPage(nodeID string, q protocol.QueryMessages) ([]protocol.Message, int, error) {
	if q.Limit <= 0 || q.Limit > 200 {
		q.Limit = 50
	}
	where := `(m.sender IN (SELECT id FROM sessions WHERE node_id = ?) OR m.recipient IN (SELECT id FROM sessions WHERE node_id = ?))`
	args := []any{nodeID, nodeID}
	withMatched := ""
	joinMatched := ""
	countQuery := `SELECT count(*) FROM messages m WHERE ` + where
	if q.SessionID != "" {
		owner, err := s.SessionNode(q.SessionID)
		if err != nil {
			return nil, 0, err
		}
		if owner != nodeID {
			return nil, 0, reject("unknown session %q", q.SessionID)
		}
		if q.Peer != "" {
			rows, err := s.db.Query(`SELECT id, name FROM sessions WHERE name <> ''`)
			if err != nil {
				return nil, 0, err
			}
			for rows.Next() {
				var id, name string
				if err := rows.Scan(&id, &name); err != nil {
					rows.Close()
					return nil, 0, err
				}
				if strings.EqualFold(name, q.Peer) {
					q.PeerIDs = append(q.PeerIDs, id)
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return nil, 0, err
			}
		}
		withMatched, args = sessionMessagesMatchedPeerSQL(q.SessionID, q.ConversationID, q.Peer, q.PeerIDs)
		joinMatched = ` JOIN matched ON matched.rid = m.rowid`
		where = `1 = 1`
		countQuery = withMatched + ` SELECT count(*) FROM matched`
	}
	if q.ConversationID != "" && q.SessionID == "" {
		where += ` AND m.conversation_id = ?`
		args = append(args, q.ConversationID)
	}
	var total int
	if err := s.db.QueryRowContext(context.Background(), countQuery, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	args = append(args, q.Limit, q.Offset)
	pageCTE := `WITH page(rid, created_at) AS MATERIALIZED (SELECT m.rowid, m.created_at FROM messages m` + joinMatched + ` WHERE ` + where + ` ORDER BY m.created_at DESC, m.rowid DESC LIMIT ? OFFSET ?)`
	if withMatched != "" {
		pageCTE = withMatched + `, page(rid, created_at) AS MATERIALIZED (SELECT m.rowid, m.created_at FROM messages m` + joinMatched + ` WHERE ` + where + ` ORDER BY m.created_at DESC, m.rowid DESC LIMIT ? OFFSET ?)`
	}
	rows, err := s.db.QueryContext(context.Background(), pageCTE+msgSelect+` JOIN page ON page.rid = m.rowid ORDER BY page.created_at DESC, page.rid DESC`, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []protocol.Message{}
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, m)
	}
	return out, total, rows.Err()
}

func sessionMessagesMatchedSQL(sessionID, conversationID string) (string, []any) {
	return sessionMessagesMatchedPeerSQL(sessionID, conversationID, "", nil)
}

func sessionMessagesMatchedPeerSQL(sessionID, conversationID, peer string, peerIDs []string) (string, []any) {
	query := `WITH matched(rid) AS (
		SELECT rowid FROM messages WHERE sender = ?`
	args := []any{sessionID}
	if conversationID != "" {
		query += ` AND conversation_id = ?`
		args = append(args, conversationID)
	}
	if peer != "" {
		ids, _ := json.Marshal(append(peerIDs, peer))
		query += ` AND (sender IN (SELECT value FROM json_each(?)) OR recipient IN (SELECT value FROM json_each(?)))`
		args = append(args, string(ids), string(ids))
	}
	query += ` UNION SELECT rowid FROM messages WHERE recipient = ?`
	args = append(args, sessionID)
	if conversationID != "" {
		query += ` AND conversation_id = ?`
		args = append(args, conversationID)
	}
	if peer != "" {
		ids, _ := json.Marshal(append(peerIDs, peer))
		query += ` AND (sender IN (SELECT value FROM json_each(?)) OR recipient IN (SELECT value FROM json_each(?)))`
		args = append(args, string(ids), string(ids))
	}
	return query + `)`, args
}

// workerNoticeLifecycleSQL is true for a worker notice that carries no content
// of its own: a start that is queued or has begun, or a start that never
// became a worker, or a difficulty assessment. The list skips these messages
// as rows and as activity, but the worker's conversation still shows them.
// The generated worker_lifecycle column is the stored, indexed form of this
// check; changing one means a new migration for the other.
func workerNoticeLifecycleSQL(alias string) string {
	return `(` + alias + `.body LIKE '[agent-net worker notice]%' AND (
	instr(` + alias + `.body, char(10)||'status: started'||char(10)) > 0 OR
	instr(` + alias + `.body, char(10)||'status: difficulty'||char(10)) > 0 OR
	instr(` + alias + `.body, char(10)||'status: queued'||char(10)) > 0 OR
	instr(` + alias + `.body, char(10)||'status: not started'||char(10)) > 0))`
}

// conversationsNormalWhere is the stored-row filter for one alias. It drops
// empty conversation ids, worker lifecycle notices, and every conversation a
// worker took part in (a worker message carries worker_side, and the whole
// conversation groups under the worker row instead). The worker conversations
// are found through messages_worker_conversations, so a page does not read the
// message bodies.
func conversationsNormalWhere(alias string) string {
	return conversationsRowWhere(alias) + `
		AND ` + alias + `.conversation_id NOT IN (
			SELECT w.conversation_id FROM messages w INDEXED BY messages_worker_conversations
			WHERE w.worker_side <> '')`
}

// conversationsRowWhere is the stored-row filter for the rows of a thread that
// has already been classified: the page kept only normal threads, so the
// conversation-wide worker test is settled and only the row flags remain.
func conversationsRowWhere(alias string) string {
	return alias + `.conversation_id <> '' AND ` + alias + `.worker_lifecycle = 0
		AND ` + alias + `.worker_side = ''`
}

// conversationsPageSQL builds one keyset page of stored threads. It groups by
// the stored pair_gid column, so messages_pair_gid supplies both the thread
// order and the latest row of each page thread. The count and the flags read
// only the page's thread ids, never the whole table, and no window function
// walks every message. normalWhere filters alias m and systemWhere filters
// alias b.
func conversationsPageSQL(normalWhere, systemWhere, cursor string, limit int) (string, []any) {
	// COUNT(*) OVER () counts the groups before the cursor and the limit, so
	// the same scan that orders the page also supplies its total.
	sqlText := `WITH page_groups AS MATERIALIZED (
		SELECT m.pair_gid AS gid, MAX(m.created_at) AS last_at, COUNT(*) OVER () AS total
		FROM messages m INDEXED BY messages_normal_threads WHERE ` + normalWhere + `
		GROUP BY m.pair_gid
	),
	page AS (
		SELECT gid, last_at, total FROM page_groups`
	args := []any{}
	if at, id, ok := parseConversationCursor(cursor); ok {
		sqlText += ` WHERE last_at < ? OR (last_at = ? AND gid < ?)`
		args = append(args, at, at, id)
	}
	sqlText += ` ORDER BY last_at DESC, gid DESC LIMIT ?),
	latest AS MATERIALIZED (
		SELECT p.gid,
			(SELECT m.rowid FROM messages m INDEXED BY messages_normal_threads
				WHERE m.pair_gid = p.gid AND m.created_at = p.last_at AND ` + conversationsRowWhere("m") + `
				ORDER BY m.rowid DESC LIMIT 1) AS rid
		FROM page p
	),
	totals AS MATERIALIZED (
		SELECT m.pair_gid AS gid, COUNT(*) AS n, MAX(m.blocked) AS blocked,
			MAX(CASE WHEN m.sender = 'agent-net' THEN 1 ELSE 0 END) AS system,
			MAX(CASE WHEN m.owner_approved <> 0
				OR EXISTS (SELECT 1 FROM sessions o WHERE o.id = m.sender AND o.harness = 'owner')
				THEN 1 ELSE 0 END) AS direct_owner
		FROM page p
		CROSS JOIN messages m INDEXED BY messages_normal_threads ON m.pair_gid = p.gid
		WHERE ` + conversationsRowWhere("m") + `
		GROUP BY m.pair_gid
	),
	sys AS MATERIALIZED (
		SELECT p.gid,
			(SELECT b.body FROM messages b INDEXED BY messages_normal_threads
				WHERE b.pair_gid = p.gid AND b.sender = 'agent-net'
				AND ` + systemWhere + ` ORDER BY b.created_at DESC, b.rowid DESC LIMIT 1) AS body,
			(SELECT b.recipient FROM messages b INDEXED BY messages_normal_threads
				WHERE b.pair_gid = p.gid AND b.sender = 'agent-net'
				AND ` + systemWhere + ` ORDER BY b.created_at DESC, b.rowid DESC LIMIT 1) AS recipient
		FROM page p
		WHERE p.gid IN (SELECT gid FROM totals WHERE system <> 0)
	)
	SELECT p.gid, p.last_at, m.id, m.sender, m.recipient, m.body, m.state, m.sender_cto, m.type, t.n,
		COALESCE(fs.name,''),
		COALESCE(rs.name,''),
		COALESCE(fs.harness, ''), COALESCE(rs.harness, ''),
		CASE WHEN t.direct_owner <> 0 THEN 1 ELSE 0 END, t.blocked, t.system,
		COALESCE(s.body, ''), COALESCE(s.recipient, ''), p.total
	FROM page p
	JOIN latest l ON l.gid = p.gid
	JOIN messages m ON m.rowid = l.rid
	JOIN totals t ON t.gid = p.gid
	LEFT JOIN sys s ON s.gid = p.gid
	LEFT JOIN sessions fs ON fs.id = m.sender
	LEFT JOIN sessions rs ON rs.id = m.recipient
	ORDER BY p.last_at DESC, p.gid DESC`
	return sqlText, append(args, limit)
}

// conversationsWorkerPageSQL builds one keyset page of worker threads. A
// worker's messages carry its id in worker_side, so the page walks
// messages_worker_side in worker order: one index-only pass groups the whole
// history, and only the latest message of each page row is read from the
// table for its body. The activity count and the blocked flag come from the
// same index, never from a body.
func conversationsWorkerPageSQL(cursor string, limit int) (string, []any) {
	sqlText := `WITH grp AS MATERIALIZED (
		SELECT m.worker_side AS sid,
			MAX(CASE WHEN m.worker_lifecycle = 0 THEN m.created_at END) AS last_at
		FROM messages m INDEXED BY messages_worker_side
		WHERE m.worker_side <> '' AND m.conversation_id <> ''
		GROUP BY m.worker_side
	),
	counted AS MATERIALIZED (
		SELECT 'worker:' || sid AS gid, sid, last_at, COUNT(*) OVER () AS total
		FROM grp WHERE last_at IS NOT NULL
	),
	page AS (
		SELECT gid, sid, last_at, total FROM counted`
	args := []any{}
	if at, id, ok := parseConversationCursor(cursor); ok {
		sqlText += ` WHERE last_at < ? OR (last_at = ? AND gid < ?)`
		args = append(args, at, at, id)
	}
	sqlText += ` ORDER BY last_at DESC, gid DESC LIMIT ?),
	latest AS MATERIALIZED (
		SELECT p.gid, p.last_at, p.total,
			(SELECT m.rowid FROM messages m INDEXED BY messages_worker_side
				WHERE m.worker_side = p.sid AND m.conversation_id <> ''
					AND m.worker_lifecycle = 0
				ORDER BY m.created_at DESC, m.rowid DESC LIMIT 1) AS rid,
			(SELECT COUNT(*) FROM messages m INDEXED BY messages_worker_side
				WHERE m.worker_side = p.sid AND m.conversation_id <> ''
					AND m.worker_lifecycle = 0) AS n,
			(SELECT MAX(m.blocked) FROM messages m INDEXED BY messages_worker_side
				WHERE m.worker_side = p.sid AND m.conversation_id <> '') AS blocked
		FROM page p
	)
	SELECT p.gid, p.last_at, m.id, m.sender, m.recipient, m.body, m.state, m.sender_cto, m.type, p.n,
		COALESCE(fs.name,''),
		COALESCE(rs.name,''),
		COALESCE(fs.harness, ''), COALESCE(rs.harness, ''), 0,
		CASE WHEN p.blocked <> 0 THEN 1 ELSE 0 END, 0, '', '', p.total
	FROM latest p
	JOIN messages m ON m.rowid = p.rid
	LEFT JOIN sessions fs ON fs.id = m.sender
	LEFT JOIN sessions rs ON rs.id = m.recipient
	ORDER BY p.last_at DESC, p.gid DESC`
	return sqlText, append(args, limit)
}

// conversationsWorkerCountSQL counts the worker threads with activity. It runs
// only at a cursor boundary where the page query returned no row to carry its
// total.
const conversationsWorkerCountSQL = `SELECT COUNT(*) FROM (
	SELECT m.worker_side FROM messages m INDEXED BY messages_worker_side
	WHERE m.worker_side <> '' AND m.conversation_id <> '' AND m.worker_lifecycle = 0
	GROUP BY m.worker_side)`

// ConversationsPage lists every stored thread on the gateway, newest activity
// first, with a keyset cursor. The caller is the owner, so it is not limited to
// one machine's sessions (docs/security.md). Peer threads group by pair_gid
// through messages_pair_gid. Workers are grouped under "worker:<session>" and
// read through the sender and recipient indexes, so a worker with a started, a
// task and a hand-back notice has one row, not three. The gateway does the
// grouping and filtering, never the screen.
func (s *Store) ConversationsPage(q protocol.QueryConversations) (protocol.ConversationPage, error) {
	page := protocol.ConversationPage{Conversations: []protocol.ConversationView{}}
	if q.Limit <= 0 || q.Limit > 500 {
		q.Limit = 50
	}
	// Read the version before the rows. A write that lands between the two is
	// then newer than the version the caller keeps, so the next poll reads
	// again instead of keeping rows that miss it.
	version := s.conversationsVersion()
	page.Version = version
	if q.IfVersion != 0 && q.Cursor == "" && q.IfVersion == version {
		return protocol.ConversationPage{Version: version, NotModified: true}, nil
	}
	normalWhere := conversationsNormalWhere("m")
	sqlText, args := conversationsPageSQL(normalWhere, conversationsNormalWhere("b"), q.Cursor, q.Limit+1)
	normal, total, err := s.scanConversations(sqlText, args...)
	if err != nil {
		return page, err
	}
	page.Total = total
	if total == 0 && q.Cursor != "" {
		// The normal page ended before the worker rows did, so no row carried
		// the thread count. Ask for it once, only on that boundary.
		countSQL := `SELECT COUNT(DISTINCT m.pair_gid) FROM messages m INDEXED BY messages_pair_gid WHERE ` + normalWhere
		if err := s.db.QueryRow(countSQL).Scan(&page.Total); err != nil {
			return page, err
		}
	}
	// The burst spread reads every message of every row on the page. The list
	// row does not need it, and a TUI page holds hundreds of rows, so the lite
	// read leaves it out.
	if !q.Lite {
		if err := s.fillHourlySpread(normal, conversationsRowWhere("m")); err != nil {
			return page, err
		}
	}
	rows := normal

	workerSQL, wargs := conversationsWorkerPageSQL(q.Cursor, q.Limit+1)
	workerRows, workerTotal, err := s.scanConversations(workerSQL, wargs...)
	if err != nil {
		return page, err
	}
	if len(workerRows) == 0 && q.Cursor != "" {
		// Same boundary as the normal page: no worker row carried the total.
		if err := s.db.QueryRow(conversationsWorkerCountSQL).Scan(&workerTotal); err != nil {
			return page, err
		}
	}
	page.Total += workerTotal
	if err := s.fillWorkerRows(workerRows); err != nil {
		return page, err
	}
	rows = append(rows, workerRows...)
	if q.Lite {
		shortenConversationRows(rows)
	}

	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].At.Equal(rows[j].At) {
			return rows[i].ID > rows[j].ID
		}
		return rows[i].At.After(rows[j].At)
	})
	if len(rows) > q.Limit {
		rows = rows[:q.Limit]
		last := rows[len(rows)-1]
		page.Next = fmt.Sprintf("%d|%s", last.At.UnixNano(), last.ID)
	}
	page.Conversations = rows
	return page, nil
}

// conversationsVersion moves whenever a write can change the list: a message
// (a new one, a skipped lifecycle notice, a new state), a session's name,
// harness or worker record, a profile name or a cited signal. It reads the
// columns by name, so a session's heartbeat does not move it. It is an
// in-memory counter, so an unchanged poll costs nothing.
//
// The high half is this store's run epoch and the low half is the write count.
// The count starts from zero in every process, so a caller must never accept a
// version from another process that happens to have climbed to the same
// number.
func (s *Store) conversationsVersion() uint64 {
	stamp := s.readStamp([]string{
		"messages", "sessions.name", "sessions.harness", "sessions.worker",
	})
	return uint64(s.convEpoch)<<32 | uint64(uint32(stamp))
}

// conversationEpochBase separates the versions of two gateway processes. The
// sequence keeps two stores in one process apart as well, so a test or a
// second store on the same database can never reuse a version.
var conversationEpochBase = func() uint32 {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return uint32(time.Now().UnixNano())
	}
	return binary.BigEndian.Uint32(b[:])
}()

var conversationEpochSeq atomic.Uint32

func newConversationEpoch() uint32 {
	return conversationEpochBase + conversationEpochSeq.Add(1)
}

// conversationListRunes is how much of a last line a list row keeps. The row
// clips the text to the panel anyway, and the full line is one keystroke away
// in the conversation the thread opens.
const conversationListRunes = 100

// shortenConversationRows cuts the long text a list row never draws in full.
func shortenConversationRows(rows []protocol.ConversationView) {
	for i := range rows {
		rows[i].LastLine = cutRunes(rows[i].LastLine, conversationListRunes)
		rows[i].SystemLine = cutRunes(rows[i].SystemLine, conversationListRunes)
		rows[i].Task = cutRunes(rows[i].Task, conversationListRunes)
	}
}

func cutRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// scanConversations reads the rows both conversation queries select. The last
// column is the total number of grouped rows, which the page query counts in
// the same pass as the groups; the worker query passes 0.
func (s *Store) scanConversations(sqlText string, args ...any) ([]protocol.ConversationView, int, error) {
	rows, err := s.db.QueryContext(context.Background(), sqlText, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []protocol.ConversationView{}
	var total int
	for rows.Next() {
		var v protocol.ConversationView
		var at int64
		var senderCTO, ownerNamed, blocked, system int
		var typ string
		if err := rows.Scan(&v.ID, &at, &v.LastMessageID, &v.From, &v.To, &v.LastLine, &v.State,
			&senderCTO, &typ, &v.Count, &v.FromName, &v.ToName,
			&v.FromHarness, &v.ToHarness, &ownerNamed, &blocked, &system, &v.SystemLine, &v.SystemTo,
			&total); err != nil {
			return nil, 0, err
		}
		v.Type = typ
		v.At = time.Unix(0, at).UTC()
		v.LastLine = conversationLine(v.LastLine)
		v.SystemLine = conversationLine(v.SystemLine)
		v.FromCTO = senderCTO != 0
		v.OwnerNamed = ownerNamed != 0
		v.Blocked = blocked != 0
		v.System = system != 0
		out = append(out, v)
	}
	return out, total, rows.Err()
}

// fillHourlySpread sets PeakHour and MedianHour on each row. The Messages tab
// marks a burst when a thread's busiest hour holds at least 20 messages and is
// more than three times its median hourly count. One read for the whole page,
// never one per row.
func (s *Store) fillHourlySpread(rows []protocol.ConversationView, rowWhere string) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]string, 0, len(rows))
	seen := map[string]bool{}
	for _, r := range rows {
		if r.ID == "" || seen[r.ID] {
			continue
		}
		seen[r.ID] = true
		ids = append(ids, r.ID)
	}
	if len(ids) == 0 {
		return nil
	}
	values := strings.TrimSuffix(strings.Repeat("(?),", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	// created_at is nanoseconds; an hour is 3.6e12 of them. pair_gid carries
	// the pair or conversation id, so the spread is over the same group the
	// row shows. The join seeks each page thread on the index; the IN-list form
	// made SQLite sort every match in a temporary tree.
	query := `WITH ids(gid) AS (VALUES ` + values + `)
		SELECT m.pair_gid, m.created_at / 3600000000000 AS hour, COUNT(*)
		FROM ids JOIN messages m INDEXED BY messages_normal_threads ON m.pair_gid = ids.gid
		WHERE ` + rowWhere + `
		GROUP BY m.pair_gid, hour`
	got, err := s.db.Query(query, args...)
	if err != nil {
		return err
	}
	defer got.Close()
	counts := map[string][]int{}
	for got.Next() {
		var id string
		var hour, n int64
		if err := got.Scan(&id, &hour, &n); err != nil {
			return err
		}
		counts[id] = append(counts[id], int(n))
	}
	if err := got.Err(); err != nil {
		return err
	}
	for i := range rows {
		hours := counts[rows[i].ID]
		rows[i].PeakHour, rows[i].MedianHour = hourlySpread(hours)
	}
	return nil
}

// hourlySpread returns the busiest hour's count and the median hourly count.
func hourlySpread(hours []int) (peak, median int) {
	if len(hours) == 0 {
		return 0, 0
	}
	sorted := append([]int(nil), hours...)
	sort.Ints(sorted)
	peak = sorted[len(sorted)-1]
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		median = sorted[mid]
	} else {
		median = (sorted[mid-1] + sorted[mid]) / 2
	}
	return peak, median
}

// fillWorkerRows fills the caller and task of the worker rows of one page. It
// reads the first task message of every worker, the worker records and the
// caller names in three reads, never two per row.
func (s *Store) fillWorkerRows(rows []protocol.ConversationView) error {
	var sessions []string
	seen := map[string]bool{}
	for i := range rows {
		session, ok := strings.CutPrefix(rows[i].ID, "worker:")
		if !ok || session == "" || seen[session] {
			continue
		}
		seen[session] = true
		sessions = append(sessions, session)
	}
	if len(sessions) == 0 {
		return nil
	}
	args := make([]any, len(sessions))
	for i, session := range sessions {
		args[i] = session
	}
	values := strings.TrimSuffix(strings.Repeat("(?),", len(sessions)), ",")
	type firstTask struct{ caller, body string }
	first := map[string]firstTask{}
	got, err := s.db.Query(`SELECT f.recipient, f.sender, m.body FROM (
		SELECT m.recipient AS recipient, m.sender AS sender, m.rowid AS rid,
			ROW_NUMBER() OVER (PARTITION BY m.recipient ORDER BY m.created_at ASC, m.rowid ASC) AS rn
		FROM messages m
		WHERE m.recipient IN (`+values+`) AND m.conversation_id <> '' AND NOT `+workerNoticeLifecycleSQL("m")+`
	) f JOIN messages m ON m.rowid = f.rid WHERE f.rn = 1`, args...)
	if err != nil {
		return err
	}
	for got.Next() {
		var session string
		var t firstTask
		if err := got.Scan(&session, &t.caller, &t.body); err != nil {
			got.Close()
			return err
		}
		first[session] = t
	}
	if err := got.Err(); err != nil {
		got.Close()
		return err
	}
	got.Close()

	type workerFact struct{ owner, task, name string }
	facts := map[string]workerFact{}
	got, err = s.db.Query(`SELECT s.id, COALESCE(json_extract(s.worker,'$.owner'),''),
		COALESCE(json_extract(s.worker,'$.task'),''), COALESCE(s.name,'')
		FROM sessions s WHERE s.id IN (`+values+`)`, args...)
	if err != nil {
		return err
	}
	for got.Next() {
		var session string
		var f workerFact
		if err := got.Scan(&session, &f.owner, &f.task, &f.name); err != nil {
			got.Close()
			return err
		}
		facts[session] = f
	}
	if err := got.Err(); err != nil {
		got.Close()
		return err
	}
	got.Close()

	// The caller name comes from the session record; the owner's does too when
	// the task message is gone. One read for both sets.
	names := map[string]string{}
	var nameIDs []string
	for _, session := range sessions {
		if caller := first[session].caller; caller != "" {
			nameIDs = append(nameIDs, caller)
		}
		if owner := facts[session].owner; owner != "" {
			nameIDs = append(nameIDs, owner)
		}
	}
	if len(nameIDs) > 0 {
		nameArgs := make([]any, len(nameIDs))
		for i, id := range nameIDs {
			nameArgs[i] = id
		}
		nameValues := strings.TrimSuffix(strings.Repeat("(?),", len(nameIDs)), ",")
		got, err = s.db.Query(`SELECT s.id, COALESCE(s.name,'')
			FROM sessions s
			WHERE s.id IN (`+nameValues+`)`, nameArgs...)
		if err != nil {
			return err
		}
		for got.Next() {
			var id, name string
			if err := got.Scan(&id, &name); err != nil {
				got.Close()
				return err
			}
			names[id] = name
		}
		if err := got.Err(); err != nil {
			got.Close()
			return err
		}
		got.Close()
	}

	for i := range rows {
		session, ok := strings.CutPrefix(rows[i].ID, "worker:")
		if !ok {
			continue
		}
		rows[i].WorkerSession = session
		caller, body := first[session].caller, first[session].body
		if body != "" {
			rows[i].Task = conversationLine(protocol.WorkerTaskSummary(body))
		}
		if caller != "" {
			rows[i].WorkerOwner = caller
			rows[i].From = caller
			rows[i].To = session
			if name := names[caller]; name != "" {
				rows[i].FromName = name
			}
		}
		if rows[i].Task != "" && rows[i].WorkerOwner != "" {
			continue
		}
		f := facts[session]
		if f.name == "" && f.owner == "" && f.task == "" {
			continue
		}
		if rows[i].Task == "" {
			rows[i].Task = conversationLine(f.task)
		}
		if rows[i].WorkerOwner == "" && f.owner != "" {
			rows[i].WorkerOwner = f.owner
			rows[i].From = f.owner
			rows[i].To = session
			if name := names[f.owner]; name != "" {
				rows[i].FromName = name
			}
		}
	}
	return nil
}

// displayName is the name the screen would draw for a session, or empty when
// its record is gone.
func (s *Store) displayName(id string) string {
	var name string
	if err := s.db.QueryRow(`SELECT COALESCE(s.name,'')
		FROM sessions s WHERE s.id = ?`, id).Scan(&name); err != nil {
		return ""
	}
	return name
}

// ConversationMessages returns every stored message of one conversation,
// newest first. A "worker:<session>" ID returns every message that involves
// that worker, including the lifecycle notices the list hides. The caller is
// the owner, so it is not limited to one machine's sessions. Agents keep the
// node-scoped MessagesPage read.
func (s *Store) ConversationMessages(conversationID string, limit int) ([]protocol.Message, error) {
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	sqlText := msgSelect + `
		WHERE m.conversation_id = ? ORDER BY m.created_at DESC, m.rowid DESC LIMIT ?`
	args := []any{conversationID, limit}
	if session, ok := strings.CutPrefix(conversationID, "worker:"); ok && session != "" {
		sqlText = msgSelect + `
			WHERE m.sender = ? OR m.recipient = ? ORDER BY m.created_at DESC, m.rowid DESC LIMIT ?`
		args = []any{session, session, limit}
	} else if strings.HasPrefix(conversationID, "pair:") {
		sqlText = msgSelect + `
			WHERE m.pair_gid = ? ORDER BY m.created_at DESC, m.rowid DESC LIMIT ?`
		args = []any{conversationID, limit}
	}
	rows, err := s.db.QueryContext(context.Background(), sqlText, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []protocol.Message{}
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// parseConversationCursor reads the Next value of a page.
func parseConversationCursor(cursor string) (int64, string, bool) {
	at, id, ok := strings.Cut(cursor, "|")
	if !ok || id == "" {
		return 0, "", false
	}
	n, err := strconv.ParseInt(at, 10, 64)
	if err != nil {
		return 0, "", false
	}
	return n, id, true
}

// conversationLine keeps the first line of a body for a list row: no control
// characters, no line break, and at most 200 characters.
func conversationLine(body string) string {
	line, _, _ := strings.Cut(body, "\n")
	line = strings.Map(func(r rune) rune {
		switch {
		case r == '\r' || r == '\t':
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, strings.TrimSpace(line))
	if r := []rune(line); len(r) > 200 {
		line = string(r[:199]) + "…"
	}
	return line
}

// SetAllOffline is run at start: no daemon is connected to a new process.
func (s *Store) SetAllOffline() error {
	_, err := s.db.Exec(`UPDATE sessions SET online = 0`)
	return err
}

func boolInt(b bool) int { return org.BoolInt(b) }

// Statements the plan test explains. Each must search by key and never scan
// messages (audit P6).
const (
	// +state keeps the state filter out of index choice. Without it the planner
	// prefers messages_state, which reads every delivered message, over the
	// batch or id lookup that the statement is written for.
	sqlReplyBatch  = `UPDATE messages SET state=? WHERE batch_id=? AND batch_id<>'' AND +state IN ('stored','dispatched','delivered','held_by_session')`
	sqlHoldCarried = `WITH RECURSIVE carried(id) AS (
			SELECT ?
			UNION
			SELECT m.id FROM messages m JOIN carried c ON m.batch_id=c.id WHERE m.batch_id<>''
		) UPDATE messages SET state=? WHERE id IN (SELECT id FROM carried) AND +state IN ('stored','dispatched','delivered')`
	sqlHoldPlain   = `UPDATE messages SET state=? WHERE id=? AND state IN ('stored','dispatched','delivered')`
	sqlHoldRetries = `DELETE FROM delivery_retries WHERE message_id IN (
			WITH RECURSIVE carried(id) AS (SELECT ? UNION SELECT m.id FROM messages m JOIN carried c ON m.batch_id=c.id WHERE m.batch_id<>'')
			SELECT id FROM carried)`
	sqlReleaseCarried = `WITH RECURSIVE carried(id) AS (
			SELECT id FROM messages WHERE batch_id=? AND batch_id<>''
			UNION
			SELECT m.id FROM messages m JOIN carried c ON m.batch_id=c.id WHERE m.batch_id<>''
		) UPDATE messages SET state=? WHERE id IN (SELECT id FROM carried) AND +state=?`
	sqlReleaseRetries = `DELETE FROM delivery_retries WHERE message_id IN (
			WITH RECURSIVE carried(id) AS (SELECT ? UNION SELECT id FROM messages WHERE batch_id=? AND batch_id<>''
				UNION SELECT m.id FROM messages m JOIN carried c ON m.batch_id=c.id WHERE m.batch_id<>'')
			SELECT id FROM carried)`
	sqlReportCarried = `WITH RECURSIVE carried(id) AS (
					SELECT id FROM messages WHERE batch_id=? AND batch_id<>''
					UNION
					SELECT m.id FROM messages m JOIN carried c ON m.batch_id=c.id WHERE m.batch_id<>''
				) UPDATE messages SET state=? WHERE id IN (SELECT id FROM carried) AND +state IN ('stored','dispatched','failed')`
	sqlExpireHeldNoteCarried = `INSERT INTO deliveries (message_id, state, detail, at)
				SELECT m.id, ?, ?, ? FROM messages m
				WHERE (m.id = ? OR (m.batch_id = ? AND m.batch_id <> '')) AND +m.state = ?
					AND NOT EXISTS (SELECT 1 FROM deliveries d WHERE d.message_id = m.id AND d.state = ?)`
	sqlExpireOriginals = `UPDATE messages SET state='expired' WHERE batch_id=? AND batch_id<>'' AND +state IN ('stored','dispatched','failed','held_by_session')`
	sqlStalledReset    = `UPDATE sessions SET stalled_since=0
		WHERE id=? AND stalled_since>0 AND (worker<>'' OR waiting<>''
		OR harness_activity / 1000000000 > stalled_since
		OR (status<>'busy'
		AND NOT EXISTS (SELECT 1 FROM messages m INDEXED BY messages_waiting WHERE m.recipient=? AND m.state IN ('stored','dispatched'))
		AND NOT EXISTS (SELECT 1 FROM delivery_retries r CROSS JOIN messages m ON m.id=r.message_id WHERE m.recipient=? AND m.state='failed')))`
	sqlExpireDue = `SELECT id FROM messages WHERE state IN ('stored','dispatched','held','held_by_session') AND expires_at <= ? AND NOT EXISTS (SELECT 1 FROM sessions r WHERE r.id=messages.recipient AND r.harness='bot' AND messages.state='stored')
		UNION
		SELECT m.id FROM delivery_retries r CROSS JOIN messages m ON m.id=r.message_id WHERE m.state='failed' AND m.expires_at <= ?`
)

// batchScope skips the recursive walk for ordinary messages.
func batchScope(q interface {
	QueryRow(string, ...any) *sql.Row
}, id string) (carrier bool, err error) {
	err = q.QueryRow(`SELECT batch_json<>'' FROM messages WHERE id=?`, id).Scan(&carrier)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return carrier, err
}

func (s *Store) expireMessage(id string, now int64) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	m, ok, err := s.message(tx, "m.id=?", id)
	if err != nil || !ok {
		return false, err
	}
	carrier := len(m.Batch) > 0
	if m.State == protocol.StateHeldBySession {
		// Keep why it ended: a held message may never have been seen, and the
		// sender reads that detail in its own list.
		if carrier {
			_, err = tx.Exec(sqlExpireHeldNoteCarried,
				protocol.StateExpired, heldExpiredDetail, now, id, id,
				protocol.StateHeldBySession, protocol.StateExpired)
		} else {
			_, err = tx.Exec(`INSERT INTO deliveries (message_id, state, detail, at)
				SELECT m.id, ?, ?, ? FROM messages m
				WHERE m.id = ? AND m.state = ?
					AND NOT EXISTS (SELECT 1 FROM deliveries d WHERE d.message_id = m.id AND d.state = ?)`,
				protocol.StateExpired, heldExpiredDetail, now, id,
				protocol.StateHeldBySession, protocol.StateExpired)
		}
		if err != nil {
			return false, err
		}
	}
	res, err := tx.Exec(`UPDATE messages SET state='expired' WHERE id=? AND (state IN ('stored','dispatched','held','held_by_session') OR (state='failed' AND EXISTS (SELECT 1 FROM delivery_retries WHERE message_id=messages.id))) AND expires_at<=?`, id, now)
	if err != nil {
		return false, err
	}
	count, err := res.RowsAffected()
	if err != nil || count == 0 {
		return false, err
	}
	// The originals of a batch expire with it.
	if carrier {
		if _, err = tx.Exec(sqlExpireOriginals, id); err != nil {
			return false, err
		}
	}
	if _, err = tx.Exec(`DELETE FROM delivery_retries WHERE message_id=?`, id); err != nil {
		return false, err
	}
	var notice protocol.Message
	noticed := false
	if m.State == protocol.StateHeld {
		// The held path answers the sender with its own reply.
		var holdKind string
		if err = tx.QueryRow(`SELECT hold_kind FROM messages WHERE id=?`, m.ID).Scan(&holdKind); err != nil {
			return false, err
		}
		if holdKind != "" {
			if err = s.heldReply(tx, m, "your request expired while waiting for the CTO rate window", "expired"); err != nil {
				return false, err
			}
		} else {
			if err = s.heldReply(tx, m, "your request expired while awaiting your user", "expired"); err != nil {
				return false, err
			}
		}
	} else if notice, noticed, err = s.expiryNotice(tx, m); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	if noticed {
		s.logMessage(notice)
	}
	return true, nil
}

// graphExclusion distinguishes older daemons from an eligible checked root.
func graphExclusion(excluded, checked bool) int {
	if excluded {
		return 1
	}
	if checked {
		return 2
	}
	return 0
}

// workerTaskForSend classifies the message once using the sending daemon's
// version. Development builds support the field; unknown versions are old.
func workerTaskForSend(q queryer, p protocol.MsgSend) (bool, error) {
	if (p.Type != "" && p.Type != protocol.TypeRequest) || p.ParentID != "" {
		return false, nil
	}
	if p.WorkerTask {
		return true, nil
	}
	var version string
	err := q.QueryRow(`SELECT n.version FROM sessions s JOIN nodes n ON n.id=s.node_id WHERE s.id=?`, p.Sender).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	version = strings.TrimPrefix(strings.TrimSpace(version), "v")
	if version == "dev" {
		return false, nil
	}
	have, ok := parseReleaseVersion(version)
	want, _ := parseReleaseVersion("0.4.130")
	if ok {
		for i := range want {
			if have[i] > want[i] {
				return false, nil
			}
			if have[i] < want[i] {
				break
			}
			if i == len(want)-1 {
				return false, nil
			}
		}
	}
	return strings.HasPrefix(p.Body, "[agent-net worker brief]"), nil
}

// SetSessionClosed keeps an owner-closed conversation offline until new activity or resume.
func (s *Store) SetSessionClosed(nodeID, sessionID string, closed bool) error {
	if !closed {
		_, err := s.db.Exec(`UPDATE sessions SET closed_at=0 WHERE id=? AND node_id=? AND harness='opencode' AND worker=''`, sessionID, nodeID)
		return err
	}
	_, err := s.db.Exec(`UPDATE sessions SET closed_at=?, online=0, status='ended', harness_lost=0 WHERE id=? AND node_id=? AND harness='opencode' AND worker=''`, s.now().UnixMilli(), sessionID, nodeID)
	return err
}

// sessionNameQuery lists the sessions whose names a new one must not repeat.
// The Pi clause matches offline rows, so it cannot use the online index. Only
// a foreground Pi session needs it; everyone else skips the scan.
func sessionNameQuery(nodeID, sessionID string, in protocol.SessionInfo) (string, []any) {
	query := `SELECT s.name, s.online,
		s.node_id, s.harness, s.mode, s.pid, s.worker FROM sessions s WHERE s.id <> ? AND
		(s.online = 1 AND NOT (` + piChildSQL + `)`
	args := []any{sessionID}
	if in.Harness == "pi" && in.Mode == protocol.ModeForeground && in.PID > 0 {
		query += ` OR (s.node_id = ? AND s.harness = 'pi' AND s.mode = 'background' AND s.pid = ? AND s.worker = '')`
		args = append(args, nodeID, in.PID)
	}
	return query + `)`, args
}

// heldReply writes a gateway-generated response in the same transaction as the decision.
func (s *Store) heldReply(tx *sql.Tx, m protocol.Message, body, reason string) error {
	now := s.now()
	id := protocol.NewID("m")
	_, err := tx.Exec(`INSERT INTO messages (id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state,sender_cto) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,0)`,
		id, m.ConversationID, m.ID, m.To, m.From, protocol.TypeReply, body, m.Hop+1, "held-"+reason+"-"+m.ID, now.UnixNano(), now.Add(protocol.DefaultTTL).UnixNano(), protocol.StateStored)
	if err != nil {
		return err
	}
	s.event(tx, "msg.stored", "", m.To, id, "type=reply")
	return nil
}
