package gateway

import (
	"reflect"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func mustExec(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// The folded values are written on the revision row: a submit that carries a
// diff stat, signals and a hand-back check stores each on the revision it
// made, and a later revision keeps its own.
func TestSubmitWritesRevisionValuesOnTheRevisionRow(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	q := r.workerSubmit("feat/columns", commitA)
	q.DiffStat = " a.go | 1 +"
	q.Signals = testSignals
	q.HandbackCheck = &protocol.HandbackCheck{Status: protocol.HandbackCheckPassed}
	id := r.submit(r.a, q).Change.Change.ID
	q.HeadCommit, q.DiffStat, q.Signals, q.HandbackCheck = commitB, " b.go | 2 ++", nil, nil
	r.submit(r.a, q)
	rows, err := r.s.db.Query(`SELECT number, diff_stat, signals<>'[]', handback_check<>'' FROM delivery_revisions WHERE change_id=? ORDER BY number`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var n int
		var stat string
		var hasSignals, hasCheck bool
		if err := rows.Scan(&n, &stat, &hasSignals, &hasCheck); err != nil {
			t.Fatal(err)
		}
		got = append(got, strings.Join([]string{stat, boolWord(hasSignals), boolWord(hasCheck)}, "/"))
	}
	if want := []string{" a.go | 1 +/yes/yes", " b.go | 2 ++/no/no"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("revision rows: %q, want %q", got, want)
	}
}

func boolWord(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
