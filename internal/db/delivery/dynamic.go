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

// Execer runs one statement; a *sql.Tx and a *db.DB both do.
type Execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// HoldCarriedRetries drops the retry rows of a message and of every original
// that is carried in its batch. sqlc cannot read the recursive walk over the
// batch, so the statement is built here.
func HoldCarriedRetries(x Execer, messageID string) error {
	_, err := x.Exec(HoldCarriedRetriesSQL, messageID)
	return err
}

// HoldCarriedRetriesSQL is the statement of HoldCarriedRetries. A test reads its
// plan, so it is exported.
const HoldCarriedRetriesSQL = `DELETE FROM delivery_retries WHERE message_id IN (
			WITH RECURSIVE carried(id) AS (SELECT ? UNION SELECT m.id FROM messages m JOIN carried c ON m.batch_id=c.id WHERE m.batch_id<>'')
			SELECT id FROM carried)`

// ReleaseCarriedRetries drops the retry rows of a message and of the originals
// that its batch carries. The batch walk starts at the message's own batch, so
// batchID is the batch of messageID.
func ReleaseCarriedRetries(x Execer, messageID, batchID string) error {
	_, err := x.Exec(ReleaseCarriedRetriesSQL, messageID, batchID)
	return err
}

// ReleaseCarriedRetriesSQL is the statement of ReleaseCarriedRetries.
const ReleaseCarriedRetriesSQL = `DELETE FROM delivery_retries WHERE message_id IN (
			WITH RECURSIVE carried(id) AS (SELECT ? UNION SELECT id FROM messages WHERE batch_id=? AND batch_id<>''
				UNION SELECT m.id FROM messages m JOIN carried c ON m.batch_id=c.id WHERE m.batch_id<>'')
			SELECT id FROM carried)`
