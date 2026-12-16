package gateway

import (
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// The friction queries that sqlc generates read a copy of the friction table in
// internal/db/friction/schema.sql. sqlc cannot read the baseline file, which
// seeds rows through a temp table, or the migration list, which is Go text.
// This test runs the copy and compares its table with the table the migrations
// make, so a migration that changes friction cannot leave the generated code
// checked against an old shape.
func TestFrictionSQLCSchemaMatchesMigratedStore(t *testing.T) {
	t.Parallel()
	ddl, err := os.ReadFile(filepath.Join("..", "db", "friction", "schema.sql"))
	if err != nil {
		t.Fatal(err)
	}
	s, _ := newTestStore(t)
	copied, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "copy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer copied.Close()
	if _, err := copied.Exec(string(ddl)); err != nil {
		t.Fatalf("the schema copy does not run: %v", err)
	}
	want := frictionShape(t, s.db)
	got := frictionShape(t, copied)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the schema copy differs from the migrated store\ncopy:  %q\nstore: %q", got, want)
	}
}

// frictionShape lists the friction columns with their types, defaults and key
// flag, whether the table is AUTOINCREMENT (ids are never reused), and the key
// columns of each index with their direction.
func frictionShape(t *testing.T, db interface {
	Query(string, ...any) (*sql.Rows, error)
}) []string {
	t.Helper()
	var out []string
	for _, query := range []string{
		`SELECT 'column ' || name || ' ' || type || ' ' || "notnull" || ' ' || quote(dflt_value) || ' ' || pk FROM pragma_table_info('friction') ORDER BY cid`,
		`SELECT 'autoincrement ' || (sql LIKE '%AUTOINCREMENT%') FROM sqlite_master WHERE type='table' AND name='friction'`,
		`SELECT 'index ' || il.name || ' ' || il."unique" || ' ' || ii.name || ' ' || ii."desc" FROM pragma_index_list('friction') il, pragma_index_xinfo(il.name) ii WHERE ii.key=1 ORDER BY il.name, ii.seqno`,
	} {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			out = append(out, v)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}
