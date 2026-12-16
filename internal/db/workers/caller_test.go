package workers

import (
	"context"
	"testing"
)

// A replaced session hands its worker runs to the session that replaced it,
// and the runs of other callers stay where they were.
func TestMoveWorkerRunCallerMovesOnlyTheNamedCallersRuns(t *testing.T) {
	db := openTestDB(t)
	if _, err := db.Exec(`INSERT INTO worker_runs(node_id,harness,outcome,ended_at,caller_session_id)
		VALUES('n','claude','done',0,'old'),('n','claude','done',0,'other')`); err != nil {
		t.Fatal(err)
	}

	q := New(db)
	if err := q.MoveWorkerRunCaller(context.Background(), MoveWorkerRunCallerParams{NewSession: "new", OldSession: "old"}); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := db.QueryRow(`SELECT group_concat(caller_session_id, ' ') FROM (SELECT caller_session_id FROM worker_runs ORDER BY id)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "new other" {
		t.Fatalf("caller sessions = %q; want new other", got)
	}
}
