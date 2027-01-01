package sessions

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// Querier is a store or a transaction that reads several rows.
type Querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// RowQuerier is a store, a transaction or a cached read that answers one row.
type RowQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

// PiChildSQL matches the SDK helper sessions an older Pi extension registered
// as independent sessions: a background non-worker whose foreground session
// shares its process. The parent must be live now or have been seen after the
// child was created, and the child likewise.
const PiChildSQL = `s.harness = 'pi' AND s.mode = 'background' AND s.pid > 0 AND s.worker = ''
	AND EXISTS (SELECT 1 FROM sessions parent WHERE parent.node_id = s.node_id
		AND parent.harness = 'pi' AND parent.mode = 'foreground' AND parent.pid = s.pid
		AND (parent.online = 1 OR parent.last_seen >= s.created_at)
		AND (s.online = 1 OR s.last_seen >= parent.created_at))`

// OwnerBlockedSQL is true for a session that waits for its owner. %[1]s is the
// session ID expression.
const OwnerBlockedSQL = `EXISTS(SELECT 1 FROM sessions w WHERE w.id=%[1]s AND w.waiting<>'')`

// StalledResetSQL clears a stall mark once a session made progress or has
// nothing pending. It is here for its INDEXED BY hint.
const StalledResetSQL = `UPDATE sessions SET stalled_since=0
		WHERE id=? AND stalled_since>0 AND (worker<>'' OR waiting<>''
		OR harness_activity / 1000000000 > stalled_since
		OR (status<>'busy'
		AND NOT EXISTS (SELECT 1 FROM messages m INDEXED BY messages_waiting WHERE m.recipient=? AND m.state IN ('stored','dispatched'))
		AND NOT EXISTS (SELECT 1 FROM delivery_retries r CROSS JOIN messages m ON m.id=r.message_id WHERE m.recipient=? AND m.state='failed')))`

// upsertSQL is here because sqlc drops the parameter in its ON CONFLICT clause.
// A worker whose run is over stays ended. A late session sync from its machine
// still lists the harness session for a moment; registering that as online and
// busy would undo the end report. Only an explicit resume (SetWorkerRunActive)
// lets the registration bring it back. The daemon knows the model it asked for
// only while the start it launched is in memory, so a report without one keeps
// the stored ask. A stood-down session that comes online again was started by
// the owner or the CTO, since nothing wakes it: the mark is over. A session
// that runs again has a folder.
const upsertSQL = `INSERT INTO sessions (id, node_id, harness, native_id, name, title, cwd, pid, status, delivery, last_seen, last_active, online,
		repo_root, repo_project, repo_remote, repo_branch, repo_worktree, mode, model, worker, worker_title, repo_description, worker_started,
		tools_version, tools_old, created_at, waiting, graph_excluded, no_project, harness_activity, idle_compacted_at, last_compacted_reason, limited_until, limited_reason, turn_error, turn_error_at, requested_model, warning)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT (node_id, harness, native_id) DO UPDATE SET
		name=excluded.name, title=excluded.title, cwd=excluded.cwd, pid=excluded.pid,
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
		requested_model=CASE WHEN excluded.requested_model<>'' THEN excluded.requested_model ELSE sessions.requested_model END,
		worker_run_active=CASE WHEN sessions.worker<>'' AND sessions.worker_run_active=0 AND sessions.status='ended'
			THEN 0 WHEN sessions.online=0 AND excluded.online=1 THEN 1 ELSE sessions.worker_run_active END,
		stood_down=CASE WHEN sessions.online=0 AND excluded.online=1 THEN '' ELSE sessions.stood_down END,
		stood_down_for=CASE WHEN sessions.online=0 AND excluded.online=1 THEN '' ELSE sessions.stood_down_for END,
		folder_gone_at=CASE WHEN excluded.online=1 THEN 0 ELSE sessions.folder_gone_at END`

// Registration is one session report as the registry stores it. Times are Unix
// nanoseconds, except the compaction, limit and turn error times, which keep
// the report's unit.
type Registration struct {
	ID, NodeID, Harness, NativeID, Name, Title, Cwd string
	PID                                             int
	Status, Delivery                                string
	LastSeen, LastActive                            int64
	Online                                          int
	Repo                                            protocol.RepoInfo
	Mode, Model, Worker, WorkerTitle                string
	WorkerStarted                                   int64
	ToolsVersion                                    string
	ToolsOld                                        int
	CreatedAt                                       int64
	Waiting                                         string
	GraphExcluded, NoProject                        int
	// HarnessActivity is the activity a new record starts from, and
	// ReportedActivity the one the harness reported, which alone moves a known
	// record.
	HarnessActivity, ReportedActivity int64
	IdleCompactedAt                   int64
	LastCompactedReason               string
	LimitedUntil                      int64
	LimitedReason, TurnError          string
	TurnErrorAt                       int64
	RequestedModel, Warning           string
}

// Upsert inserts the session, or updates the record of the same machine,
// harness and native ID.
func Upsert(q interface {
	Exec(string, ...any) (sql.Result, error)
}, r Registration) error {
	_, err := q.Exec(upsertSQL,
		r.ID, r.NodeID, r.Harness, r.NativeID, r.Name, r.Title, r.Cwd, r.PID, r.Status, r.Delivery, r.LastSeen, r.LastActive, r.Online,
		r.Repo.Root, r.Repo.Project, r.Repo.Remote, r.Repo.Branch, r.Repo.Worktree, r.Mode, r.Model, r.Worker, r.WorkerTitle,
		r.Repo.Description, r.WorkerStarted, r.ToolsVersion, r.ToolsOld, r.CreatedAt, r.Waiting,
		r.GraphExcluded, r.NoProject, r.HarnessActivity,
		r.IdleCompactedAt, r.LastCompactedReason, r.LimitedUntil, r.LimitedReason,
		r.TurnError, r.TurnErrorAt, r.RequestedModel, r.Warning, r.ReportedActivity)
	return err
}

// CopyProfile gives a session that has not announced the profile of another.
// It is here because sqlc cannot parse UPDATE ... FROM.
func CopyProfile(q interface {
	Exec(string, ...any) (sql.Result, error)
}, from, to string, announcedAt int64) error {
	_, err := q.Exec(`UPDATE sessions SET function=o.function, announced_project=o.announced_project, capabilities=o.capabilities, task=o.task, expertise=o.expertise, announced_at=?
		FROM sessions o WHERE o.id=? AND sessions.id=? AND sessions.announced_at=0`, announcedAt, from, to)
	return err
}

// ---- agent rows ----

// agentSelectTemplate is the select of an agent row. It is here because the
// graph fragments it takes are built by the caller, its WHERE clause differs by
// reader, and the live session count is read two ways, with the same value:
//   - one has a subquery for each, which runs for that row. It suits one
//     session or a few.
//   - list reads each from a join on a table that is worked out once for the
//     whole query. It suits the list of every session, where the subqueries
//     ran once per row.
const agentSelectTemplate = `SELECT s.id, s.node_id, COALESCE(n.hostname, '-'), s.harness, s.cwd, s.native_id, s.status,
	CASE WHEN s.harness='bot' THEN EXISTS(SELECT 1 FROM apps a WHERE a.id=s.node_id AND a.kind='bot' AND a.revoked_at IS NULL) ELSE s.online END, s.last_seen, s.last_active,
	s.name, s.repo_description, s.announced_project,
	s.capabilities, s.task,
	s.repo_root, s.repo_project, s.repo_remote, s.repo_branch, s.repo_worktree, s.mode, s.model, s.pid, s.worker, s.repo_description,
	s.peer_trust, s.expertise, s.title, s.created_at, s.tools_version, s.tools_old, s.waiting, COALESCE((SELECT NULLIF(r.display_name,r.id) FROM repos r WHERE r.id=COALESCE(NULLIF(s.repo_project,''),s.announced_project)),''),
	CASE WHEN @REGISTEREDMERGER@ THEN 'merger' ELSE '' END,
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
 COALESCE((SELECT a.lead_session FROM agents a WHERE a.id=s.agent_id)=s.id AND s.agent_id=(@REPOTOPAGENT@) AND NOT @MERGERAGENT@ AND s.replaced_by='' AND s.archived_at=0,0),
	EXISTS(SELECT 1 FROM repos rp WHERE rp.id=s.repo_id AND rp.lead_agent_id=s.agent_id AND (SELECT a.lead_session FROM agents a WHERE a.id=s.agent_id)=s.id AND s.replaced_by='' AND s.archived_at=0),
 @COUNT@
 s.owner_used_at, s.owner_uses, s.pinned_at, s.idle_compacted_at, s.last_compacted_reason,
 s.stalled_since,
 COALESCE((SELECT COUNT(*) FROM messages mw WHERE mw.recipient=s.id AND mw.state='stored' AND mw.batch_id=''),0),
 COALESCE((SELECT COUNT(*) FROM messages mw WHERE mw.recipient=s.id AND mw.state='dispatched' AND mw.batch_id=''),0),
 s.limited_until, s.limited_reason, s.turn_error, s.turn_error_at, s.replaced_by, s.busy_since, s.requested_model, s.warning
	FROM sessions s LEFT JOIN nodes n ON n.id = s.node_id@JOINS@`

const (
	// agentRepoCountWhere is what makes a session count toward its Repo's
	// live session count. x is the session.
	agentRepoCountWhere = `x.online=1 AND x.archived_at=0 AND x.replaced_by='' AND x.worker='' AND x.harness NOT IN ('owner','cto','bot') AND x.id<>COALESCE((SELECT value FROM gateway_state WHERE key='cto_session'),'') AND NOT EXISTS(SELECT 1 FROM repos pm WHERE pm.merger_session=x.id)`

	agentListJoins = `
	LEFT JOIN (SELECT x.repo_id AS repo_id, COUNT(*) AS n FROM sessions x WHERE ` + agentRepoCountWhere + ` GROUP BY x.repo_id) rc ON rc.repo_id=s.repo_id`
)

// GraphSQL holds the graph's conditions on an agent row: whether session s is
// its repo's registered merger, the top agent of s.repo_id, and whether s
// holds a merger agent.
type GraphSQL struct{ RegisteredMerger, RepoTopAgent, MergerAgent string }

// AgentSelects returns the two selects of an agent row, which scanAgent reads.
func AgentSelects(g GraphSQL) (one, list string) {
	build := func(count, joins string) string {
		return strings.NewReplacer("@REGISTEREDMERGER@", g.RegisteredMerger, "@REPOTOPAGENT@", g.RepoTopAgent,
			"@MERGERAGENT@", g.MergerAgent, "@COUNT@", count, "@JOINS@", joins).Replace(agentSelectTemplate)
	}
	return build(`(SELECT COUNT(*) FROM sessions x WHERE x.repo_id=s.repo_id AND `+agentRepoCountWhere+`),`, ""),
		build(`COALESCE(rc.n,0),`, agentListJoins)
}

// scanAgent reads one row of an agent select.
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

// AgentByID reads one unarchived agent row with the select one.
func AgentByID(q RowQuerier, one, id string) (protocol.AgentView, error) {
	return scanAgent(q.QueryRow(one+` WHERE s.archived_at=0 AND s.id = ? AND (n.id IS NOT NULL OR s.harness='bot')`, id))
}

// WorkerByRef reads a worker by its session ID or its worker ID, archived or
// not. When worker IDs are shared, the one owned by owner comes first. Who may
// act on the worker is the caller rule's business, so this read does not filter
// by owner.
func WorkerByRef(q RowQuerier, one, ref, owner string) (protocol.AgentView, error) {
	a, err := scanAgent(q.QueryRow(one+` WHERE s.worker<>'' AND s.id=? AND n.id IS NOT NULL LIMIT 1`, ref))
	if !errors.Is(err, sql.ErrNoRows) {
		return a, err
	}
	return scanAgent(q.QueryRow(one+` WHERE s.worker<>'' AND (CASE WHEN json_valid(s.worker) THEN json_extract(s.worker, '$.id') END)=? AND n.id IS NOT NULL ORDER BY (CASE WHEN json_valid(s.worker) THEN json_extract(s.worker, '$.owner') END=?) DESC LIMIT 1`, ref, owner))
}

// AgentFilter is the part of a list request that the select applies itself.
type AgentFilter struct {
	Harness                   string
	OnlineOnly, IncludeOwners bool
	// Owners keeps only these sessions and the workers they started that are
	// online or ended at or after RecentSince.
	Owners      []string
	RecentSince int64
}

// ListAgents reads the unarchived agent rows that match f, without the Pi
// helper sessions, latest first.
func ListAgents(q Querier, sel string, f AgentFilter) ([]protocol.AgentView, error) {
	// The harness filter is applied here too, so the select list (a dozen
	// subqueries per row) is only worked out for the sessions that stay.
	where, args := ``, []any{}
	if f.Harness != "" {
		where, args = ` AND s.harness=?`, append(args, f.Harness)
	}
	// These two keep the rows that the caller would drop from being built. A
	// bot's online state is computed from its last request, so the column does
	// not decide it.
	if f.OnlineOnly {
		where += ` AND (s.online=1 OR s.harness='bot')`
	}
	if !f.IncludeOwners && f.Harness != protocol.OwnerHarness {
		where += ` AND s.harness<>'owner'`
	}
	if len(f.Owners) > 0 {
		// s.worker is empty for a session that is not a worker, and
		// json_extract fails on an empty string, so the CASE guards it.
		// A panel shows the running workers and the ones that ended in
		// the last two minutes (workersView), so leave the older ended
		// workers in the store: a session that has started dozens of
		// them made every poll tens of KB for rows nobody sees.
		marks := strings.TrimSuffix(strings.Repeat("?,", len(f.Owners)), ",")
		where += ` AND (s.id IN (` + marks + `) OR (CASE WHEN s.worker<>'' THEN json_extract(s.worker,'$.owner') END IN (` + marks + `) AND (s.online=1 OR (s.status='ended' AND s.last_seen>=?))))`
		for i := 0; i < 2; i++ {
			for _, o := range f.Owners {
				args = append(args, o)
			}
		}
		args = append(args, f.RecentSince)
	}
	return agentRows(q, sel+` WHERE s.archived_at=0 AND (n.id IS NOT NULL OR s.harness='bot') AND NOT (`+PiChildSQL+`)`+where+` ORDER BY s.last_seen DESC, s.id`, args...)
}

// AgentsWhere reads the agent rows that match a WHERE clause built by the
// caller, by session ID.
func AgentsWhere(q Querier, sel, where string, args ...any) ([]protocol.AgentView, error) {
	return agentRows(q, sel+` WHERE `+where+` ORDER BY s.id`, args...)
}

func agentRows(q Querier, query string, args ...any) ([]protocol.AgentView, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []protocol.AgentView{}
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ArchiveScopeWhere is the AgentsWhere clause of the rows an archive request
// can change: unarchived ones, or archived ones to restore, of one project
// when project is given. Bots have no machine record.
func ArchiveScopeWhere(restore bool, project *string) (string, []any) {
	where := "s.archived_at=0"
	if restore {
		where = "s.archived_at<>0"
	}
	var args []any
	if project != nil {
		where += ` AND CASE WHEN s.no_project<>0 THEN '' ELSE COALESCE(NULLIF(s.repo_project,''),s.announced_project) END=?`
		args = append(args, *project)
	}
	return where + ` AND (n.id IS NOT NULL OR s.harness='bot')`, args
}

// ---- held starts ----

// Hold is a session start that waits for its Agent: the sessions that existed
// before the launch, and the native IDs that failed starts named.
type Hold struct {
	Node, Harness    string
	Existing, Failed []string
}

// HeldWhere is the condition on sessions alias that one of the holds covers the
// session. It is built at run time, one term per hold.
func HeldWhere(alias string, holds []Hold) (string, []any) {
	var parts []string
	var args []any
	for _, h := range holds {
		existing, _ := json.Marshal(h.Existing)
		natives, _ := json.Marshal(h.Failed)
		parts = append(parts, `(`+alias+`.node_id=? AND `+alias+`.harness=? AND `+alias+`.worker='' AND `+alias+`.id NOT IN (SELECT value FROM json_each(?)) AND `+alias+`.native_id NOT IN (SELECT value FROM json_each(?)))`)
		args = append(args, h.Node, h.Harness, string(existing), string(natives))
	}
	if len(parts) == 0 {
		return "0", nil
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

// ClearHeldAgent takes the Agent from session id when a hold covers it. held
// and args come from HeldWhere on "sessions".
func ClearHeldAgent(q interface {
	Exec(string, ...any) (sql.Result, error)
}, id, held string, args []any) error {
	_, err := q.Exec(`UPDATE sessions SET agent_id=NULL WHERE id=? AND `+held, append([]any{id}, args...)...)
	return err
}

// IsHeld says whether a hold covers session id. held and args come from
// HeldWhere on "s".
func IsHeld(q RowQuerier, id, held string, args []any) (bool, error) {
	var pending bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions s WHERE s.id=? AND `+held+`)`, append([]any{id}, args...)...).Scan(&pending)
	return pending, err
}

// The WHERE clauses over sessions that pick which rows take their default
// Agent. The org store appends them to its own statement.
const (
	WhereMachineHarness = `node_id=? AND harness=?`
	WhereSession        = `id=?`
)

// ---- names ----

// NameQuery lists the sessions whose names a new one must not repeat.
// The Pi clause matches offline rows, so it cannot use the online index. Only
// a foreground Pi session needs it; everyone else skips the scan. piPID is the
// process of that session, or zero for any other.
func NameQuery(nodeID, sessionID string, piPID int) (string, []any) {
	query := `SELECT s.name, s.online,
	s.node_id, s.harness, s.mode, s.pid, s.worker FROM sessions s WHERE s.id <> ? AND
	(s.online = 1 AND NOT (` + PiChildSQL + `)`
	args := []any{sessionID}
	if piPID > 0 {
		query += ` OR (s.node_id = ? AND s.harness = 'pi' AND s.mode = 'background' AND s.pid = ? AND s.worker = '')`
		args = append(args, nodeID, piPID)
	}
	return query + `)`, args
}

// NameHeld says whether a live session other than the two given ones shows
// name. It uses the same rule as NameQuery: a name is taken by an online
// session, and the owner's name wins over the automatic one.
func NameHeld(q RowQuerier, name, sessionID, otherID string) (bool, error) {
	var held bool
	err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM sessions s
		WHERE s.id NOT IN (?, ?) AND s.online = 1 AND NOT (`+PiChildSQL+`)
		AND s.name = ?)`, sessionID, otherID, name).Scan(&held)
	return held, err
}

// ConsoleSessions counts the sessions the console lists. It shares PiChildSQL.
func ConsoleSessions(q RowQuerier) (int, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM sessions s LEFT JOIN nodes n ON n.id=s.node_id
   WHERE s.archived_at=0 AND s.harness <> 'owner' AND (n.id IS NOT NULL OR s.harness='bot') AND NOT (` + PiChildSQL + `)`).Scan(&n)
	return n, err
}

// ---- report skipping ----

// ReportColumns reads, as one string, the columns of a session that the
// delivery sweeps depend on. Time stamps that advance with activity and a
// worker's token counters are left out. A session that is not stored gives "".
func ReportColumns(q RowQuerier, nodeID, harness, native string) (string, error) {
	return reportColumns(q, `node_id=? AND harness=? AND native_id=?`, nodeID, harness, native)
}

// ReportColumnsByID is ReportColumns of the session with this ID.
func ReportColumnsByID(q RowQuerier, id string) (string, error) {
	return reportColumns(q, `id=?`, id)
}

// reportColumns is here because its two readers share one column list.
func reportColumns(q RowQuerier, where string, args ...any) (string, error) {
	var key string
	err := q.QueryRow(`SELECT json_array(id,online,status,waiting,name,title,cwd,pid,delivery,mode,model,CASE WHEN json_valid(worker) THEN json_remove(worker,'$.context_tokens','$.context_limit','$.tokens','$.usage') ELSE worker END,worker_title,worker_run_active,
		repo_root,repo_project,repo_remote,repo_branch,repo_worktree,repo_description,repo_id,agent_id,no_project,graph_excluded,
		limited_until,limited_reason,idle_compacted_at,tools_version,tools_old,archived_at,harness_lost,warning)
		FROM sessions WHERE `+where, args...).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return key, err
}

// ---- worker rows ----

// WorkerRecord is what a session's record says about its worker.
type WorkerRecord struct{ Owner, Task, Name string }

// WorkerRecords reads the worker records of the sessions in ids, which must not
// be empty.
func WorkerRecords(q Querier, ids []string) (map[string]WorkerRecord, error) {
	values, args := valueList(ids)
	rows, err := q.Query(`SELECT s.id, COALESCE(json_extract(s.worker,'$.owner'),''),
		COALESCE(json_extract(s.worker,'$.task'),''), COALESCE(s.name,'')
		FROM sessions s WHERE s.id IN (`+values+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]WorkerRecord{}
	for rows.Next() {
		var id string
		var r WorkerRecord
		if err := rows.Scan(&id, &r.Owner, &r.Task, &r.Name); err != nil {
			return nil, err
		}
		out[id] = r
	}
	return out, rows.Err()
}

// Names reads the names of the sessions in ids, which must not be empty.
func Names(q Querier, ids []string) (map[string]string, error) {
	values, args := valueList(ids)
	rows, err := q.Query(`SELECT s.id, COALESCE(s.name,'')
		FROM sessions s
		WHERE s.id IN (`+values+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = name
	}
	return out, rows.Err()
}

func valueList(ids []string) (string, []any) {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return strings.TrimSuffix(strings.Repeat("(?),", len(ids)), ","), args
}

// ---- standing loops ----

// loopColumns is the stored state of a loop, l being agent_loops.
const loopColumns = `COALESCE(l.started_at,0),COALESCE(l.last_at,0),COALESCE(l.sent_at,0),COALESCE(l.session_id,''),COALESCE(l.day,''),
	COALESCE(l.day_ticks,0),COALESCE(l.day_progress,0),COALESCE(l.streak,0),COALESCE(l.last_open,0),COALESCE(l.last_msgs,0),
	COALESCE(l.announced,0),COALESCE(l.awaiting,0),COALESCE(l.counted,0),COALESCE(l.paused,0),COALESCE(l.last_result,'')`

// Loop is a node's loop: the JSON values of its settings and the stored state.
type Loop struct {
	Node, Every, Prompt, Mode, Plan, Level string
	Stored                                 bool
	StartedAt, LastAt, SentAt              int64
	SessionID, Day                         string
	DayTicks, DayProgress, Streak          int
	LastOpen, LastMsgs                     int
	Announced, Awaiting, Counted           bool
	Paused                                 int
	LastResult                             string
}

// Loops reads every node with a loop setting, and every stored loop whose
// setting is gone, in one statement. Both halves read primary keys. It is here
// because they share one column list, and sqlc types the second half's literal
// columns as any.
func Loops(q Querier) ([]Loop, error) {
	rows, err := q.Query(`SELECT v.scope,v.value,
		COALESCE((SELECT p.value FROM setting_values p WHERE p.key='loop.prompt' AND p.level=v.level AND p.scope=v.scope AND p.item=''),''),
		COALESCE((SELECT p.value FROM setting_values p WHERE p.key='loop.mode' AND p.level=v.level AND p.scope=v.scope AND p.item=''),'""'),
		COALESCE((SELECT p.value FROM setting_values p WHERE p.key='loop.plan' AND p.level=v.level AND p.scope=v.scope AND p.item=''),'""'),
		l.node IS NOT NULL,` + loopColumns + `,
		v.level
		FROM setting_values v LEFT JOIN agent_loops l ON l.node=v.scope
		WHERE v.key='loop.every' AND v.level IN ('repo', 'agent') AND v.item=''
		UNION ALL
		SELECT l.node,'""','','""','""',1,` + loopColumns + `,
		COALESCE((SELECT level FROM setting_values WHERE key='loop.every' AND scope=l.node AND item='' LIMIT 1),'repo')
		FROM agent_loops l WHERE NOT EXISTS (SELECT 1 FROM setting_values v
		WHERE v.key='loop.every' AND v.level IN ('repo', 'agent') AND v.item='' AND v.scope=l.node)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Loop
	for rows.Next() {
		var l Loop
		var announced, awaiting, counted int
		if err := rows.Scan(&l.Node, &l.Every, &l.Prompt, &l.Mode, &l.Plan, &l.Stored, &l.StartedAt, &l.LastAt, &l.SentAt, &l.SessionID, &l.Day,
			&l.DayTicks, &l.DayProgress, &l.Streak, &l.LastOpen, &l.LastMsgs, &announced, &awaiting, &counted, &l.Paused, &l.LastResult, &l.Level); err != nil {
			return nil, err
		}
		l.Announced, l.Awaiting, l.Counted = announced != 0, awaiting != 0, counted != 0
		out = append(out, l)
	}
	return out, rows.Err()
}

// ---- stalls ----

// waitsForOthersSQL is true for a session that waits for work it handed to
// others: a worker it started is online, or another session has claimed an
// open step task of a change it submitted. It has no output while it waits, and
// 20 minutes or more of that is normal (decision of 2026-11-12).
const waitsForOthersSQL = `(EXISTS(SELECT 1 FROM sessions w WHERE w.online=1 AND w.worker<>'' AND json_extract(w.worker,'$.owner')=s.id)
 OR EXISTS(SELECT 1 FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
 WHERE c.caller=s.id AND c.state='open' AND t.claimed_by<>'' AND t.claimed_by<>s.id))`

// StallCandidate is a live session as the stall check reads it.
type StallCandidate struct {
	ID, Harness, Status, Worker, Waiting, Repo, Task string
	Online                                           int
	Active, Pending                                  int64
	StalledSince, AskedFor, AskedAt                  int64
	WaitsForOthers                                   bool
}

// StallCandidates reads the live sessions the stall check tests. It is here for
// its INDEXED BY hint.
func StallCandidates(q Querier) ([]StallCandidate, error) {
	rows, err := q.Query(`WITH open_pending AS MATERIALIZED (
 SELECT s.id AS recipient,MIN(m.created_at) AS created_at
 FROM sessions s JOIN messages m INDEXED BY messages_waiting
  ON m.recipient=s.id AND m.state IN ('stored','dispatched')
 WHERE s.harness IN ('claude','codex','opencode','pi') AND s.online=1 AND s.worker='' AND s.waiting=''
  GROUP BY s.id
), retry_pending AS MATERIALIZED (
 SELECT m.recipient,MIN(m.created_at) AS created_at
 FROM delivery_retries r CROSS JOIN messages m ON m.id=r.message_id
 WHERE m.state='failed' GROUP BY m.recipient
)
 SELECT s.id,s.harness,s.status,s.online,s.worker,s.waiting,
 COALESCE(NULLIF(s.repo_project,''),s.announced_project),s.harness_activity,s.task,
 CASE WHEN op.created_at IS NULL THEN COALESCE(rp.created_at,0)
  WHEN rp.created_at IS NULL THEN op.created_at
  ELSE MIN(op.created_at,rp.created_at) END,
 s.stalled_since,s.stall_asked_for,s.stall_asked_at,
 ` + waitsForOthersSQL + `
 FROM sessions s
 LEFT JOIN open_pending op ON op.recipient=s.id
 LEFT JOIN retry_pending rp ON rp.recipient=s.id
 WHERE s.harness IN ('claude','codex','opencode','pi') AND s.online=1 AND s.worker='' AND s.waiting=''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StallCandidate
	for rows.Next() {
		var c StallCandidate
		if err := rows.Scan(&c.ID, &c.Harness, &c.Status, &c.Online, &c.Worker, &c.Waiting, &c.Repo, &c.Active, &c.Task, &c.Pending,
			&c.StalledSince, &c.AskedFor, &c.AskedAt, &c.WaitsForOthers); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ResetStalled runs StalledResetSQL for session id.
func ResetStalled(q interface {
	Exec(string, ...any) (sql.Result, error)
}, id string) error {
	_, err := q.Exec(StalledResetSQL, id, id, id)
	return err
}

// TouchSessionHeartbeat advances only the heartbeat columns of session id
// forward. It leaves online, status, waiting, repo, agent and archive columns
// untouched, so a delayed heartbeat flush can never undo a later state change.
func TouchSessionHeartbeat(q interface {
	Exec(string, ...any) (sql.Result, error)
}, id string, lastSeen, lastActive, harnessActivity int64) (sql.Result, error) {
	return q.Exec(`UPDATE sessions
SET last_seen = CASE WHEN last_seen < ? THEN ? ELSE last_seen END,
    last_active = CASE WHEN last_active < ? THEN ? ELSE last_active END,
    harness_activity = CASE WHEN harness_activity < ? THEN ? ELSE harness_activity END
WHERE id = ?
  AND (last_seen < ? OR last_active < ? OR harness_activity < ?)`,
		lastSeen, lastSeen,
		lastActive, lastActive,
		harnessActivity, harnessActivity,
		id,
		lastSeen, lastActive, harnessActivity)
}

// NameRow is one row of a NameQuery.
type NameRow struct {
	Name          string
	Online        int
	NodeID        string
	Harness, Mode string
	PID           int
	Worker        string
}

// NameRows reads the rows of a statement that NameQuery built.
func NameRows(q Querier, query string, args ...any) ([]NameRow, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NameRow
	for rows.Next() {
		var r NameRow
		if err := rows.Scan(&r.Name, &r.Online, &r.NodeID, &r.Harness, &r.Mode, &r.PID, &r.Worker); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
