package workers

import (
	"math"
	"strings"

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
