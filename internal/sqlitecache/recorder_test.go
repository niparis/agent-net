package sqlitecache

import (
	"context"
	"database/sql"
	"reflect"
	"sync"
	"testing"
)

// recorded runs run under a context with a new recorder and returns it.
func recorded(t testing.TB, run func(ctx context.Context)) *ReadRecorder {
	t.Helper()
	r := NewReadRecorder()
	run(WithReadRecorder(context.Background(), r))
	return r
}

func mustRead(t testing.TB, ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, query string) {
	t.Helper()
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	for rows.Next() {
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func wantKeys(t testing.TB, r *ReadRecorder, colTables map[string]bool, want ...string) {
	t.Helper()
	if got := r.Keys(colTables); !reflect.DeepEqual(nonNil(got), nonNil(want)) {
		t.Errorf("keys = %v, want %v", got, want)
	}
}

func TestRecorderKeepsTheTablesAndColumnsOfItsContext(t *testing.T) {
	db, _ := openTables(t, 16, "")
	// Twice: the second run uses the kept statement, which is not prepared again.
	for i := 0; i < 2; i++ {
		r := recorded(t, func(ctx context.Context) {
			mustRead(t, ctx, db, `SELECT v FROM a WHERE n=1`)
			var n int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM b`).Scan(&n); err != nil {
				t.Fatal(err)
			}
		})
		if r.Unknown() {
			t.Fatal("the statements are known")
		}
		if got, want := r.Reads(), []string{"a", "b"}; !reflect.DeepEqual(got, want) {
			t.Errorf("reads = %v, want %v", got, want)
		}
		if got, want := r.ReadColumns(), []string{"a.n", "a.v"}; !reflect.DeepEqual(got, want) {
			t.Errorf("columns = %v, want %v", got, want)
		}
		wantKeys(t, r, nil, "a", "b")
	}
	// A statement without the context records nothing.
	r := recorded(t, func(context.Context) { mustRead(t, context.Background(), db, `SELECT v FROM c`) })
	wantKeys(t, r, nil)
}

func TestRecorderNamesColumnsOnlyForTheColumnTables(t *testing.T) {
	db, _ := openTables(t, 16, "")
	r := recorded(t, func(ctx context.Context) {
		mustRead(t, ctx, db, `SELECT v FROM a`)
		mustRead(t, ctx, db, `SELECT v FROM b`)
		// No column: the read depends on which rows exist.
		mustRead(t, ctx, db, `SELECT count(*) FROM c`)
	})
	wantKeys(t, r, map[string]bool{"a": true, "c": true}, "a.v", "b", "c")
}

func TestRecorderLeavesOutTheJSONTableFunctions(t *testing.T) {
	db, _ := openTables(t, 16, "")
	r := recorded(t, func(ctx context.Context) {
		mustRead(t, ctx, db, `SELECT v FROM a WHERE n IN (SELECT value FROM json_each('[1]'))`)
		mustRead(t, ctx, db, `SELECT key FROM json_tree('{"x":1}')`)
	})
	wantKeys(t, r, nil, "a")
}

func TestRecorderFollowsATransaction(t *testing.T) {
	db, _ := openTables(t, 16, "")
	r := recorded(t, func(ctx context.Context) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		// Tx.Query has no context: the transaction's recorder takes it.
		rows, err := tx.Query(`SELECT v FROM a`)
		if err != nil {
			t.Fatal(err)
		}
		rows.Close()
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM b`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		// After the end of the transaction the connection records nothing.
		mustRead(t, context.Background(), db, `SELECT v FROM c`)
	})
	wantKeys(t, r, nil, "a", "b")
}

func TestRecorderIsUnknownForAStatementItCannotDescribe(t *testing.T) {
	// A script is not kept, so its tables are not known.
	db, _ := openTables(t, 16, "")
	r := recorded(t, func(ctx context.Context) { mustRead(t, ctx, db, `SELECT v FROM a; SELECT v FROM b`) })
	if !r.Unknown() {
		t.Error("a script left the recorder known")
	}
	// With no statement cache nothing is described.
	off, _ := openTables(t, 0, "")
	r = recorded(t, func(ctx context.Context) { mustRead(t, ctx, off, `SELECT v FROM a`) })
	if !r.Unknown() {
		t.Error("a statement of a connector without a cache left the recorder known")
	}
}

func TestRecorderTakesOnlyTheStatementsOfItsOwnContext(t *testing.T) {
	_, c, _ := openPair(t)
	reader := sql.OpenDB(c)
	defer reader.Close()
	mustExec(t, reader, `CREATE TABLE u (n INTEGER PRIMARY KEY)`)
	var wg sync.WaitGroup
	got := [2]*ReadRecorder{}
	for i, query := range []string{`SELECT name FROM t`, `SELECT n FROM u`} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i] = recorded(t, func(ctx context.Context) {
				for j := 0; j < 50; j++ {
					rows, err := reader.QueryContext(ctx, query)
					if err != nil {
						t.Error(err)
						return
					}
					rows.Close()
				}
			})
		}()
	}
	wg.Wait()
	wantKeys(t, got[0], nil, "t")
	wantKeys(t, got[1], nil, "u")
}

func TestRecorderMergeAddsReadsAndUnknown(t *testing.T) {
	db, _ := openTables(t, 16, "")
	inner := recorded(t, func(ctx context.Context) {
		mustRead(t, ctx, db, `SELECT v FROM b`)
		mustRead(t, ctx, db, `SELECT v FROM c; SELECT 1`)
	})
	outer := recorded(t, func(ctx context.Context) { mustRead(t, ctx, db, `SELECT v FROM a`) })
	outer.Merge(inner)
	if !outer.Unknown() {
		t.Error("the merge dropped unknown")
	}
	wantKeys(t, outer, nil, "a", "b")
	// A context without a recorder gives nil, which takes and gives nothing.
	none := ReadRecorderFrom(context.Background())
	none.Merge(inner)
	outer.Merge(none)
}

func TestObserverSaysWhetherARecorderTookAStatement(t *testing.T) {
	db, c := openTables(t, 16, "")
	var seen []bool
	c.SetObserver(func(s Statement) { seen = append(seen, s.Recorded) })
	defer c.SetObserver(nil)
	mustRead(t, context.Background(), db, `SELECT v FROM a`)
	recorded(t, func(ctx context.Context) { mustRead(t, ctx, db, `SELECT v FROM a`) })
	if want := []bool{false, true}; !reflect.DeepEqual(seen, want) {
		t.Errorf("recorded = %v, want %v", seen, want)
	}
}
