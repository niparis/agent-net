package delivery

import (
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// All automatic notice paths use the same predicate. Its one parameter is the
// store clock in Unix seconds, so tests and dispatch agree and the SQL text,
// and with it the prepared statement, stays the same.
const StepNotWaitingSQL = `(t.waiting_at=0 OR
 EXISTS(SELECT 1 FROM delivery_evidence e WHERE e.change_id=t.change_id AND e.at>t.waiting_at) OR
 (CASE WHEN t.waiting_until<>0 THEN t.waiting_until ELSE t.waiting_at END)+86400<=?)`

type waitingKey struct {
	id       string
	revision int
	ref      protocol.StepRef
}

func (s *Store) changeListWaiting(changes []protocol.Change) (map[waitingKey]string, error) {
	out := make(map[waitingKey]string)
	if len(changes) == 0 {
		return out, nil
	}
	raw, err := changeListKeys(changes)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT t.change_id,t.revision,t.step,t.for_step,t.after_merge,t.waiting_reason,t.waiting_at,t.waiting_until
		FROM json_each(?) j JOIN delivery_step_tasks t ON t.change_id=json_extract(j.value,'$.id') AND t.revision=json_extract(j.value,'$.revision')
		WHERE NOT `+StepNotWaitingSQL, string(raw), s.now().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k waitingKey
		var after int
		var reason string
		var at, until int64
		if err := rows.Scan(&k.id, &k.revision, &k.ref.Step, &k.ref.For, &after, &reason, &at, &until); err != nil {
			return nil, err
		}
		k.ref.AfterMerge = after != 0
		out[k] = waitingNote(reason, until)
	}
	return out, rows.Err()
}

func waitingNote(reason string, until int64) string {
	note := "waiting on " + reason
	if until != 0 {
		note += " (until " + time.Unix(until, 0).UTC().Format(time.RFC3339) + ")"
	}
	return note
}

func (s *Store) StepWaiting(t TaskTarget) (bool, string, error) {
	var reason string
	var at, until int64
	var active int
	err := s.db.QueryRow(`SELECT waiting_reason,waiting_at,waiting_until,NOT `+StepNotWaitingSQL+` FROM delivery_step_tasks t WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=?`, s.now().Unix(), t.id, t.revision, t.ref.Step, t.ref.For, boolInt(t.ref.AfterMerge)).Scan(&reason, &at, &until, &active)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	return active != 0, waitingNote(reason, until), nil
}

func (s *Store) WasWaiting(targets []TaskTarget) string {
	var lines []string
	for _, t := range targets {
		var reason string
		if err := s.db.QueryRow(`SELECT waiting_reason FROM delivery_step_tasks WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=?`, t.id, t.revision, t.ref.Step, t.ref.For, boolInt(t.ref.AfterMerge)).Scan(&reason); err == nil && reason != "" {
			lines = append(lines, "was waiting on: "+protocol.NeutralizeMarkers(reason))
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n" + strings.Join(lines, "\n")
}

// Waiting checks claim eligibility without taking the claim or writing evidence.
func (s *Store) reportStepWaiting(machine string, q protocol.StepReportRequest) (protocol.StepReportResult, error) {
	c, ok, err := QueryChange(s.db, `id=?`, q.ChangeID)
	if err != nil {
		return protocol.StepReportResult{}, err
	}
	if !ok {
		return protocol.StepReportResult{}, reject("unknown change %q", q.ChangeID)
	}
	p, err := s.Pipeline(c.Project)
	if err != nil {
		return protocol.StepReportResult{}, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return protocol.StepReportResult{}, err
	}
	defer tx.Rollback()
	c, _, err = QueryChange(tx, `id=?`, q.ChangeID)
	if err != nil {
		return protocol.StepReportResult{}, err
	}
	want := c.HeadCommit
	if q.AfterMerge {
		want = c.MergedCommit
	}
	if (q.AfterMerge && c.State != protocol.ChangeMerged) || (!q.AfterMerge && c.State != protocol.ChangeOpen) || q.Commit != want {
		return protocol.StepReportResult{}, reject("%s is not open on the requested commit", q.StepRef)
	}
	if err := s.checkApprovalTaskPolicy(tx, c, p, q.StepRef); err != nil {
		return protocol.StepReportResult{}, err
	}
	if err := checkStepReady(tx, c, p, q.StepRef); err != nil {
		return protocol.StepReportResult{}, err
	}
	found, err := CheckNodeTask(tx, c, q.StepRef, q.SessionID, machine, false, false, s.deps.MergerLeads)
	if err != nil {
		return protocol.StepReportResult{}, err
	}
	if !found {
		return protocol.StepReportResult{}, missingTaskError(tx, c, q.StepRef, "no ready node task for %s")
	}
	var until int64
	if q.Until != "" {
		parsed, _ := time.Parse(time.RFC3339, q.Until)
		until = parsed.Unix()
	}
	if _, err := tx.Exec(`UPDATE delivery_step_tasks SET waiting_reason=?,waiting_at=?,waiting_until=? WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=?`, strings.TrimSpace(q.Note), s.now().Unix(), until, c.ID, c.Revision, q.Step, q.For, boolInt(q.AfterMerge)); err != nil {
		return protocol.StepReportResult{}, err
	}
	// Retire a queued notice too: a report may arrive during the batch window.
	if _, err := tx.Exec(`UPDATE messages SET state='expired' WHERE state IN ('stored','dispatched') AND id IN (SELECT d.value FROM delivery_step_tasks t, json_each(t.notices) d WHERE t.change_id=? AND t.revision=? AND t.step=? AND t.for_step=? AND t.after_merge=?)`, c.ID, c.Revision, q.Step, q.For, boolInt(q.AfterMerge)); err != nil {
		return protocol.StepReportResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return protocol.StepReportResult{}, err
	}
	v, err := s.ChangeView(c, p, false)
	// A wait writes no evidence, but the reply still names the step and the
	// result: a caller reads "step" and "result" to see what was recorded.
	ev := protocol.Evidence{ChangeID: c.ID, Revision: c.Revision, StepRef: q.StepRef, Result: protocol.StepResultWaiting, Commit: q.Commit, Note: strings.TrimSpace(q.Note)}
	return protocol.StepReportResult{Evidence: ev, Change: v}, err
}
