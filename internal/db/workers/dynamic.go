package workers

import (
	"database/sql"
	"math"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The statements whose SQL is built at run time. sqlc needs the text of a
// statement, so the column list and the placeholders of a pick insert are put
// together here.

// pickRowColumns are the columns of pick_candidates, in the order
// InsertPickRows writes them.
const pickRowColumns = `run_id,pos,name,harness,provider,model,effort,rule,bucket_lo,bucket_hi,fallback,` +
	`cell_score,cell_low,cell_high,cell_n,is_allowed,is_qualified,is_prior,is_best,is_chosen,is_winner,left_out_reason,` +
	`cost_known,cost_recorded,price_unknown,cost_per_run,p_clean,rescue_cost,expected_cost,` +
	`pace_room,pace_factor,adjusted_cost,weight,probability,skipped_reason,explore,` +
	`explore_credit_before,explore_credit_after,margin`

// InsertPickRows stores the rows of one pick, one per candidate in roster
// order. The run id and the position make a row unique, so a repeat write of
// the same pick is a no-op. A level pick reads no cell and no cost, so those
// columns are NULL for it.
func InsertPickRows(q DBTX, runID string, rows []protocol.PickCandidate) error {
	if len(rows) == 0 {
		return nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", strings.Count(pickRowColumns, ",")+1), ",")
	stmt, err := q.PrepareContext(stmtCtx, `INSERT OR IGNORE INTO pick_candidates (`+pickRowColumns+`) VALUES (`+placeholders+`)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for pos, r := range rows {
		level := r.Rule == protocol.PickRuleLevel
		// nullIf is NULL for a level pick, and the value otherwise.
		nullIf := func(v any) any {
			if level {
				return nil
			}
			return v
		}
		expected, adjusted := r.ExpectedCost, r.AdjustedCost
		// SQLite stores infinity as a real, preserving an unbounded result
		// without a schema change.
		if r.CostUnbounded {
			expected, adjusted = math.Inf(1), math.Inf(1)
		}
		if _, err := stmt.ExecContext(stmtCtx, runID, pos, r.Name, r.Harness, r.Provider, r.Model, r.Effort, r.Rule, r.BucketLo, r.BucketHi, r.Fallback,
			nullIf(r.Cell.Score), nullIf(r.Cell.Lo), nullIf(r.Cell.Hi), nullIf(r.Cell.N),
			boolInt(r.Allowed), boolInt(r.Qualified), boolInt(r.Prior), boolInt(r.Best), boolInt(r.Chosen), boolInt(r.Winner), r.LeftOutReason,
			nullIf(boolInt(r.CostKnown)), nullIf(boolInt(r.CostRecorded)), nullIf(boolInt(r.PriceUnknown)),
			nullIf(r.CostPerRun), nullIf(r.PClean), nullIf(r.RescueCost), nullIf(expected),
			optionalFloat(r.PaceRoom), r.PaceFactor, nullIf(adjusted), r.Weight, r.Probability, r.SkippedReason, boolInt(r.Explore),
			optionalFloat(r.ExploreCreditBefore), optionalFloat(r.ExploreCreditAfter), optionalFloat(r.Margin)); err != nil {
			return err
		}
	}
	return nil
}

// RunLookup is one log entry whose assessment and notice the log asks for.
type RunLookup struct {
	Session   string
	StartedAt int64
	EndedAt   int64
	Running   bool
}

// RunLookupRow is what one log entry needs besides its own run row.
type RunLookupRow struct {
	Assessment sql.NullString // the assessment, as JSON
	Notice     sql.NullString // the body of the worker's final notice
}

// WorkerRunLookups finds, for every entry, its assessment and its notice in one
// statement. A log has up to 200 entries, and a statement per lookup costs more
// than the lookup.
//
// An assessment's started_at is Unix nanoseconds, taken when the judge was asked
// a few seconds before the run, while worker_runs.started_at is Unix seconds.
// The latest assessment at or before the run's start plus a small margin matches
// the run, never one from a later start. Continuations reuse a session, so the
// start matters, not only the session. A running entry has no notice yet.
//
// The row count decides the statement's shape, so it is built here.
func WorkerRunLookups(q DBTX, entries []RunLookup) ([]RunLookupRow, error) {
	out := make([]RunLookupRow, len(entries))
	if len(entries) == 0 {
		return out, nil
	}
	var b strings.Builder
	args := make([]any, 0, 5*len(entries))
	b.WriteString(`WITH q(i,sid,assessed_before,notice_from,notice_to) AS (VALUES `)
	for i, r := range entries {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`(?,?,?,?,?)`)
		noticeFrom, noticeTo := r.StartedAt*int64(time.Second), (r.EndedAt+60)*int64(time.Second)
		if r.Running {
			noticeFrom, noticeTo = 1, 0 // nothing is in this range
		}
		args = append(args, i, r.Session, r.StartedAt*int64(time.Second)+int64(5*time.Second), noticeFrom, noticeTo)
	}
	b.WriteString(`) SELECT q.i,
 (SELECT json_object('run_id',run_id,'session_id',session_id,'started_at',started_at,'reasoning',reasoning,'scope',scope,'coupling',coupling,'uncertainty',uncertainty,'verification',verification,'risk',risk,'d',d,'label',label,'judge_harness',judge_harness,'judge_model',judge_model,'reasons',json(reasons),'picker_label',picker_label,'picker_note',picker_note,'error',error)
  FROM worker_assessments WHERE session_id=q.sid AND started_at<=q.assessed_before ORDER BY started_at DESC, assessed_at DESC LIMIT 1),
 (SELECT body FROM messages WHERE sender=q.sid AND created_at>=q.notice_from AND created_at<=q.notice_to AND body LIKE '[agent-net worker notice]%' AND body NOT LIKE '%status: difficulty%' AND body NOT LIKE '%status: started%' ORDER BY created_at LIMIT 1)
 FROM q`)
	rows, err := q.QueryContext(stmtCtx, b.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var i int
		var l RunLookupRow
		if err := rows.Scan(&i, &l.Assessment, &l.Notice); err != nil {
			return nil, err
		}
		out[i] = l
	}
	return out, rows.Err()
}

// boolInt maps a bool to the integer the workers tables store.
func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// optionalFloat is the value of a float the picker may not have read, or NULL.
func optionalFloat(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}
