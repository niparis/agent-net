package delivery

import (
	"database/sql"
	"strings"
)

// Querier is the handle the delivery package passes to its readers: a *sql.Tx,
// a *db.DB, or the gateway's handle with the same two methods. The statements
// here are built from the fragments in fragments.go, which sqlc cannot read,
// so they take this handle and not the context-based one that sqlc needs.
type Querier interface {
	QueryRow(query string, args ...any) *sql.Row
	Query(query string, args ...any) (*sql.Rows, error)
}

// StepClaimedBy is the session that claims a step of a change revision, or ""
// with sql.ErrNoRows when no task of that step exists. It is the one static
// statement here: the caller API hands in this non-context handle, so it is
// kept beside the statements that share its shape.
func StepClaimedBy(q Querier, change string, revision int, step, forStep string, afterMerge int) (string, error) {
	var claimed string
	err := q.QueryRow(`SELECT claimed_by FROM delivery_step_tasks
		WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=?`,
		change, revision, step, forStep, afterMerge).Scan(&claimed)
	return claimed, err
}

// HolderActs says whether session acts for the holder of a caller step of change.
func HolderActs(q Querier, change, holder, session string) (bool, error) {
	var ok bool
	err := q.QueryRow(`WITH holder(id) AS (VALUES(?)) SELECT EXISTS(SELECT 1 FROM delivery_changes c, sessions s,holder h WHERE c.id=? AND s.id=? AND `+CallerHolderActs+`)`,
		holder, change, session).Scan(&ok)
	return ok, err
}

// AgentLiveSession says whether a live session of agent can stand for a caller
// that is gone: session "" asks about any live session of the agent. It is the
// check CallerAgentSession makes for a caller step, without the step's owner
// exclusion, which needs a change. The worker caller rule uses it
// (sessions.WorkerCallerStands), so both rules read liveness the same way.
func AgentLiveSession(q interface {
	QueryRow(query string, args ...any) *sql.Row
}, agent, session string) (bool, error) {
	var ok bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions x WHERE x.agent_id=? AND (?='' OR x.id=?) AND `+LiveSessionSQL+`)`,
		agent, session, session).Scan(&ok)
	return ok, err
}

// HolderGone is true when the holder of a caller step of change is no longer live.
func HolderGone(q Querier, change, holder string) (bool, error) {
	var gone bool
	err := q.QueryRow(`WITH holder(id) AS (VALUES(?)) SELECT `+CallerHolderGone+` FROM delivery_changes c, holder h WHERE c.id=?`,
		holder, change).Scan(&gone)
	return gone, err
}

// LeadStandsFor says whether session is the live lead of the agent that holds a
// caller step of change while the holder is gone.
func LeadStandsFor(q Querier, change, holder, session string) (bool, error) {
	var ok bool
	err := q.QueryRow(`WITH holder(id) AS (VALUES(?))
 SELECT EXISTS(SELECT 1 FROM delivery_changes c, sessions s, holder h
 WHERE c.id=? AND s.id=? AND `+LiveSessionSQLFor("s")+` AND (
 (`+CallerHolderAgent+`<>'' AND s.agent_id=`+CallerHolderAgent+` AND `+CallerAgentLead("s")+`)))`, holder, change, session).Scan(&ok)
	return ok, err
}

// StepHolderRow is one step of the change list, with whether its holder is online.
type StepHolderRow struct {
	ChangeID   string
	Revision   int64
	Step       string
	ForStep    string
	AfterMerge int64
	Online     int64
}

// StepHolderLiveness reads, for each step named in the JSON list inputs, whether
// the holder of its caller step is online.
func StepHolderLiveness(q Querier, inputs string) ([]StepHolderRow, error) {
	rows, err := q.Query(`WITH holders AS MATERIALIZED (SELECT json_extract(value,'$.change') AS change_id,
		json_extract(value,'$.id') AS id,json_extract(value,'$.revision') AS revision,json_extract(value,'$.step') AS step,json_extract(value,'$.for') AS for_step,
		json_extract(value,'$.after') AS after_merge FROM json_each(?))
		SELECT c.id,h.revision,h.step,h.for_step,h.after_merge,`+CallerHolderLive+` FROM holders h JOIN delivery_changes c ON c.id=h.change_id`, inputs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StepHolderRow
	for rows.Next() {
		var r StepHolderRow
		if err := rows.Scan(&r.ChangeID, &r.Revision, &r.Step, &r.ForStep, &r.AfterMerge, &r.Online); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// StepTaskOffer is an open step task and the session it is offered to.
type StepTaskOffer struct {
	ChangeID   string
	Revision   int64
	Step       string
	ForStep    string
	AfterMerge int64
	OwnerNode  string
	SessionID  string
	Urgent     int64
}

// StepTaskOffers reads the unclaimed caller-owned tasks and the sessions each is
// offered to. change narrows it to one change and session to one session; both
// are optional, and an empty change ignores session.
func StepTaskOffers(q Querier, leads, change, session, callerOwner string) ([]StepTaskOffer, error) {
	// Who a caller's step is offered to depends on the task alone, and finding
	// it reads the live sessions. MATERIALIZED finds it once per task, not once
	// for each online session the task is compared with.
	holders := CallerHoldersSQL
	args := []any{leads}
	if change != "" {
		holders = strings.TrimSuffix(holders, ")") + ` WHERE t.change_id=?)`
		args = append(args, change)
	}
	query := `WITH ` + holders + `, offered AS MATERIALIZED (SELECT t.rowid AS task,` + CallerLiveSession + ` AS session
		FROM delivery_step_tasks t CROSS JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
		JOIN holders h ON h.task=t.rowid WHERE t.claimed_by='' AND t.owner_node=?)
		SELECT t.change_id,t.revision,t.step,t.for_step,t.after_merge,t.owner_node,s.id,t.urgent
		FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
		JOIN sessions s ON s.online=1 AND s.worker=''
		WHERE t.claimed_by='' AND c.state IN ('open','merged')
		AND ((t.owner_node='/merger' AND ` + MergerSessionSQL("s") + `) OR (t.owner_node=? AND s.id=(SELECT f.session FROM offered f WHERE f.task=t.rowid)) OR ` + SessionRepoSQL + `=t.owner_node)
		AND s.harness NOT IN ('owner','bot','cto')
        AND NOT EXISTS (SELECT 1 FROM messages m
        WHERE m.id=` + SessionNoticeSQL + ` AND m.state<>'expired')`
	args = append(args, callerOwner, callerOwner)
	if change != "" {
		query += ` AND t.change_id=? AND s.id=?`
		args = append(args, change, session)
	}
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StepTaskOffer
	for rows.Next() {
		var o StepTaskOffer
		if err := rows.Scan(&o.ChangeID, &o.Revision, &o.Step, &o.ForStep, &o.AfterMerge, &o.OwnerNode, &o.SessionID, &o.Urgent); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// OfflineStepOwner is an offline session that a step task of a change is for.
type OfflineStepOwner struct {
	SessionID string
	ChangeID  string
}

// OfflineStepOwners reads the offline sessions that unclaimed merger or caller
// tasks are waiting for. The caller rows hold a read connection, so the caller
// reads them all before it wakes anyone.
func OfflineStepOwners(q Querier, leads, mergerOwner, callerOwner string) ([]OfflineStepOwner, error) {
	rows, err := q.Query(`WITH `+CallerHoldersSQL+` SELECT DISTINCT s.id,t.change_id
  FROM delivery_step_tasks t CROSS JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
  JOIN holders h ON h.task=t.rowid CROSS JOIN sessions s ON s.id=CASE t.owner_node WHEN ? THEN (SELECT pm.merger_session FROM repos pm WHERE pm.id=c.project)
   ELSE h.id END
  WHERE t.claimed_by=''
  AND s.online=0 AND s.harness IN ('claude','codex','opencode','agy') AND s.worker=''
  AND ((t.after_merge=0 AND c.state='open') OR (t.after_merge=1 AND c.state='merged'))
  AND (t.owner_node=? OR (t.owner_node=? AND NOT `+CallerHolderLive+`))
  AND NOT EXISTS (SELECT 1 FROM messages m
   WHERE m.id=`+SessionNoticeSQL+` AND m.state<>'expired')`, leads, mergerOwner, mergerOwner, callerOwner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OfflineStepOwner
	for rows.Next() {
		var o OfflineStepOwner
		if err := rows.Scan(&o.SessionID, &o.ChangeID); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// ChangesInState returns the rows of the changes in state, with ChangeColumns.
// The caller scans them, because the change row type is the delivery package's.
// The caller must close the rows.
func ChangesInState(q Querier, state string) (*sql.Rows, error) {
	return q.Query(`SELECT `+ChangeColumns+` FROM delivery_changes WHERE state=?`, state)
}

// Execer is the handle the delivery writers pass in: a *sql.Tx or a *sql.DB.
type Execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ActiveChangeRows reads the changes that are open or merged, in submit order,
// with ChangeColumns. The caller scans them and closes the rows.
func ActiveChangeRows(q Querier) (*sql.Rows, error) {
	return q.Query(`SELECT ` + ChangeColumns + ` FROM delivery_changes WHERE state IN ('open','merged') ORDER BY seq`)
}

// ChangeRowByID reads the row of change id, with ChangeColumns.
func ChangeRowByID(q Querier, id string) *sql.Row {
	return q.QueryRow(`SELECT `+ChangeColumns+` FROM delivery_changes WHERE id = ?`, id)
}

// OpenChangeOnBranchRow reads the open change of project on branch, with ChangeColumns.
func OpenChangeOnBranchRow(q Querier, project, branch string) *sql.Row {
	return q.QueryRow(`SELECT `+ChangeColumns+` FROM delivery_changes WHERE project = ? AND branch = ? AND state = 'open'`, project, branch)
}

// OtherOpenChangeOnBranchRow reads the open change of project on branch, other
// than change id, with ChangeColumns.
func OtherOpenChangeOnBranchRow(q Querier, project, branch, id string) *sql.Row {
	return q.QueryRow(`SELECT `+ChangeColumns+` FROM delivery_changes WHERE project = ? AND branch = ? AND state = 'open' AND id <> ?`, project, branch, id)
}

// ChangeListFilter narrows the change list. Active keeps the open and merged
// changes; otherwise State, when set, keeps that one state. Before, when
// HasBefore, keeps the changes submitted before that sequence number.
type ChangeListFilter struct {
	Active    bool
	State     string
	Project   string
	Branch    string
	Caller    string
	HasBefore bool
	Before    int64
	Limit     int
}

// ChangeListRows reads the page of changes that f selects, newest first, with
// ChangeColumns and one row past f.Limit so the caller sees whether a next page
// exists. The caller scans them and closes the rows.
func ChangeListRows(q Querier, f ChangeListFilter) (*sql.Rows, error) {
	where, args := "1=1", []any{}
	switch {
	case f.Active:
		where += ` AND state IN ('open', 'merged')`
	case f.State != "":
		where += ` AND state = ?`
		args = append(args, f.State)
	}
	if f.Project != "" {
		where += ` AND project = ?`
		args = append(args, f.Project)
	}
	if f.Branch != "" {
		where += ` AND (branch = ? OR EXISTS (SELECT 1 FROM delivery_revisions r WHERE r.change_id=delivery_changes.id AND r.branch=?))`
		args = append(args, f.Branch, f.Branch)
	}
	if f.Caller != "" {
		where += ` AND caller = ?`
		args = append(args, f.Caller)
	}
	if f.HasBefore {
		where += ` AND seq < ?`
		args = append(args, f.Before)
	}
	return q.Query(`SELECT `+ChangeColumns+` FROM delivery_changes WHERE `+where+` ORDER BY seq DESC LIMIT ?`, append(args, f.Limit+1)...)
}

// ChangeEvidenceRows reads every piece of evidence of change id, oldest first.
// The caller scans them and closes the rows.
func ChangeEvidenceRows(q Querier, id string) (*sql.Rows, error) {
	return q.Query(`SELECT change_id, revision, step, for_step, after_merge, result, commit_hash, fields, by_session, reported_by, by_model, by_model_family, note, at
		FROM delivery_evidence WHERE change_id = ? ORDER BY seq`, id)
}

// ChangeListEvidenceRows reads the evidence of the changes named in the JSON
// list ids, oldest first. The caller scans them and closes the rows.
func ChangeListEvidenceRows(q Querier, ids string) (*sql.Rows, error) {
	return q.Query(`SELECT change_id, revision, step, for_step, after_merge, result, commit_hash, fields, by_session, reported_by, by_model, by_model_family, note, at
		FROM delivery_evidence WHERE change_id IN (SELECT value FROM json_each(?)) ORDER BY seq`, ids)
}

// The notice links of a step task: d.key is the session a notice went to, and
// d.value is its message.
const noticeLinksSQL = `delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id JOIN json_each(t.notices) d`

// liveNoticeSQL holds for a link whose task is open on the current revision, in
// the phase where it can be reported, and unclaimed or claimed by that session.
const liveNoticeSQL = `t.revision=c.revision AND (t.claimed_by='' OR t.claimed_by=d.key) AND ((t.after_merge=0 AND c.state='open') OR (t.after_merge=1 AND c.state='merged'))`

// UnlinkedStepWhere selects the step notices that no live task points at. The
// gateway checks it with the notice lifecycle.
const UnlinkedStepWhere = `sender='agent-net' AND state IN ('stored','dispatched') AND idem_key GLOB 'step_*'
 AND NOT EXISTS (SELECT 1 FROM ` + noticeLinksSQL + ` WHERE d.value=messages.id AND ` + liveNoticeSQL + `)`

// StepNoticeCurrent says whether the notice with message id is still the live
// notice of a task that can be reported. Filtering on m.id makes SQLite seek
// the messages primary key instead of walking messages_state.
func StepNoticeCurrent(q Querier, id string) (bool, error) {
	var current int
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM `+noticeLinksSQL+` JOIN messages m ON m.id=d.value
		WHERE m.id=? AND `+liveNoticeSQL+` AND m.state IN ('stored','dispatched','failed'))`, id).Scan(&current)
	return current != 0, err
}

// StepNoticeRecorded says whether a live, unexpired notice of this step went to
// session. A task is handed out once; an expired notice lets a fresh one go.
// The notice is looked up through the task's own notice map, so it needs the
// key that sqlc cannot read.
func StepNoticeRecorded(q Querier, change string, revision int, step, forStep string, afterMerge bool, session string) (bool, error) {
	var recorded int
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM delivery_step_tasks t, json_each(t.notices) d JOIN messages m ON m.id=d.value
		WHERE t.change_id=? AND t.revision=? AND t.step=? AND t.for_step=? AND t.after_merge=? AND d.key=?
		AND m.state<>'expired')`,
		change, revision, step, forStep, boolInt(afterMerge), session).Scan(&recorded)
	return recorded != 0, err
}

// RetireChangeNotices expires the undelivered notices that the open tasks of
// change no longer back: an obsolete revision, or a session that lost its claim.
func RetireChangeNotices(ex Execer, change string) error {
	_, err := ex.Exec(`UPDATE messages SET state='expired' WHERE state IN ('stored','dispatched') AND id IN (
		SELECT d.value FROM `+noticeLinksSQL+` WHERE t.change_id=? AND NOT (`+liveNoticeSQL+`))
		AND NOT EXISTS (SELECT 1 FROM `+noticeLinksSQL+` WHERE d.value=messages.id AND `+liveNoticeSQL+`)`, change)
	return err
}

// RetireUnlinkedStepNotices expires the step notices that no task points at any
// more. It returns how many it expired.
func RetireUnlinkedStepNotices(ex Execer) (int64, error) {
	res, err := ex.Exec(`UPDATE messages SET state='expired' WHERE ` + UnlinkedStepWhere)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// EndStepTasks deletes the open tasks that match where, a condition over the
// table alias t, and expires the undelivered notices that only they pointed at.
// A task that is done keeps no data: its evidence is the record. The typed
// functions below call it. The org package passes its own condition through
// the gateway, so the condition stays a string here.
func EndStepTasks(ex Execer, where string, args ...any) error {
	if _, err := ex.Exec(`UPDATE messages SET state='expired' WHERE state IN ('stored','dispatched')
		AND id IN (SELECT d.value FROM delivery_step_tasks t, json_each(t.notices) d WHERE `+where+`)
		AND id NOT IN (SELECT d.value FROM delivery_step_tasks t, json_each(t.notices) d WHERE NOT (`+where+`))`, append(args, args...)...); err != nil {
		return err
	}
	_, err := ex.Exec(`DELETE FROM delivery_step_tasks AS t WHERE `+where, args...)
	return err
}

// EndChangeTasks ends every open task of change.
func EndChangeTasks(ex Execer, change string) error {
	return EndStepTasks(ex, `t.change_id=?`, change)
}

// EndPhaseTasks ends the open tasks of change whose phase has ended in state: a
// before-merge task once the change merged, and any task once it is done or stopped.
func EndPhaseTasks(ex Execer, change, state string) error {
	return EndStepTasks(ex, `t.change_id=? AND ((t.after_merge=0 AND ?<>'open') OR (t.after_merge=1 AND ?<>'merged'))`, change, state, state)
}

// EndRevisionPhaseTasks is EndPhaseTasks for one revision of change.
func EndRevisionPhaseTasks(ex Execer, change string, revision int, state string) error {
	return EndStepTasks(ex, `t.change_id=? AND t.revision=? AND ((t.after_merge=0 AND ?<>'open') OR (t.after_merge=1 AND ?<>'merged'))`,
		change, revision, state, state)
}

// EndStepTaskOf ends the open tasks of one step of change revision.
func EndStepTaskOf(ex Execer, change string, revision int, step, forStep string, afterMerge bool) error {
	return EndStepTasks(ex, `t.change_id=? AND t.revision=? AND t.step=? AND t.for_step=? AND t.after_merge=?`,
		change, revision, step, forStep, boolInt(afterMerge))
}

// StepKey names one step of a change revision: the step, the step it is for,
// and whether it runs after merge.
type StepKey struct {
	Step       string
	For        string
	AfterMerge bool
}

// EndUnkeptStepTasks ends the unclaimed tasks of change revision, except those
// of the keep steps. A claimed task is left alone.
func EndUnkeptStepTasks(ex Execer, change string, revision int, keep []StepKey) error {
	args := []any{change, revision}
	where := `t.change_id=? AND t.revision=? AND t.claimed_by=''`
	for _, k := range keep {
		where += ` AND NOT (t.step=? AND t.for_step=? AND t.after_merge=?)`
		args = append(args, k.Step, k.For, boolInt(k.AfterMerge))
	}
	return EndStepTasks(ex, where, args...)
}

// StepNodeOffMachine says whether node has a session or a project on a machine
// other than machine. A change branch must then be pushed to origin first.
func StepNodeOffMachine(q Querier, node, machine string) (bool, error) {
	var found int
	err := q.QueryRow(`SELECT EXISTS(
		SELECT 1 FROM sessions s
		WHERE `+SessionRepoSQL+`=? AND s.node_id<>? AND s.worker=''
		AND s.harness NOT IN ('owner','bot','cto')
		UNION ALL SELECT 1 FROM projects WHERE name=? AND node_id<>? AND graph_excluded<>1)`,
		node, machine, node, machine).Scan(&found)
	return found != 0, err
}

// NodeOnline says whether a session that can act on steps runs for node: 1 or 0.
func NodeOnline(q Querier, node string) (int, error) {
	var online int
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions s
		WHERE s.online=1 AND s.worker='' AND s.harness NOT IN ('owner','bot','cto')
		AND `+SessionRepoSQL+`=?)`, node).Scan(&online)
	return online, err
}

// CallerHolderOnline says whether the holder of a caller step of change can act
// now, or another live session of its agent can: 1 or 0.
func CallerHolderOnline(q Querier, holder, change string) (int, error) {
	var online int
	err := q.QueryRow(`WITH holder(id) AS (VALUES(?)) SELECT `+CallerHolderLive+` FROM delivery_changes c, holder h WHERE c.id=?`,
		holder, change).Scan(&online)
	return online, err
}

// OnlineSessionRepos returns the repos among the JSON list names that have an
// online session which can act on steps.
func OnlineSessionRepos(q Querier, names string) ([]string, error) {
	rows, err := q.Query(`SELECT DISTINCT `+SessionRepoSQL+` FROM sessions s
		WHERE s.online=1 AND s.worker='' AND s.harness NOT IN ('owner','bot','cto')
		AND `+SessionRepoSQL+` IN (SELECT value FROM json_each(?))`, names)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// SessionRoute is where a session runs and what it serves.
type SessionRoute struct {
	Repo    string
	Worker  string
	Online  int
	Harness string
	Node    string
	Agent   string
}

// SessionRouteOf reads the route of session id. A missing session is
// sql.ErrNoRows.
func SessionRouteOf(q Querier, id string) (SessionRoute, error) {
	var r SessionRoute
	err := q.QueryRow(`SELECT `+SessionRepoSQL+`,s.worker,s.online,s.harness,s.node_id,COALESCE(s.agent_id,'')
		FROM sessions s WHERE s.id=?`, id).Scan(&r.Repo, &r.Worker, &r.Online, &r.Harness, &r.Node, &r.Agent)
	return r, err
}

// AttachCallerNotice records a notice of message msgID to session to on the
// unclaimed caller steps of change revision that the caller's holders are
// offered. It returns how many tasks took the notice.
func AttachCallerNotice(ex Execer, leads, to, msgID string, at int64, change string, revision int, callerOwner string) (int64, error) {
	res, err := ex.Exec(`WITH `+CallerHoldersSQL+` UPDATE delivery_step_tasks AS t SET notices=json_patch(notices,json_object(?,?)),last_notice_at=?
		WHERE t.change_id=? AND t.revision=? AND t.owner_node=? AND t.claimed_by=''
		AND (SELECT h.id FROM holders h WHERE h.task=t.rowid)=?`,
		leads, to, msgID, at, change, revision, callerOwner, to)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// MoveStepNotices moves the notices that oldID holds on the steps of open and
// merged changes to newID, and reports how many step tasks it changed. Decision
// 0148 sends a caller step to any live session of the agent, so both sessions can
// hold a notice for the same step. The notice of newID stays. The notice of oldID
// for such a step expires and is dropped, so it neither wakes the old session nor
// reaches the new one twice.
func MoveStepNotices(q Execer, oldID, newID string) (int64, error) {
	const (
		oldNotice = `json_extract(notices,'$."'||?||'"')`
		newNotice = oldNotice
		live      = `change_id IN (SELECT id FROM delivery_changes WHERE state IN ('open','merged'))`
		duplicate = live + ` AND ` + oldNotice + ` IS NOT NULL AND ` + newNotice + ` IS NOT NULL`
	)
	if _, err := q.Exec(`UPDATE messages SET state='expired' WHERE state IN ('held','stored','dispatched','failed')
		AND id IN (SELECT `+oldNotice+` FROM delivery_step_tasks WHERE `+duplicate+`)`, oldID, oldID, newID); err != nil {
		return 0, err
	}
	steps := []struct {
		query string
		args  []any
	}{
		{`UPDATE delivery_step_tasks SET notices=json_remove(notices,'$."'||?||'"') WHERE ` + duplicate, []any{oldID, oldID, newID}},
		{`UPDATE delivery_step_tasks SET notices=json_set(json_remove(notices,'$."'||?||'"'),'$."'||?||'"',` + oldNotice + `) WHERE ` + live + ` AND ` + oldNotice + ` IS NOT NULL`, []any{oldID, newID, oldID, oldID}},
	}
	var changed int64
	for _, step := range steps {
		res, err := q.Exec(step.query, step.args...)
		if err != nil {
			return 0, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, err
		}
		changed += n
	}
	return changed, nil
}
