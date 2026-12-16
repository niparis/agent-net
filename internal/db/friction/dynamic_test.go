package friction

import (
	"database/sql"
	"path/filepath"
	"slices"
	"testing"

	storedb "github.com/niparis/agent-net/internal/db"
	"github.com/niparis/agent-net/internal/protocol"
	_ "modernc.org/sqlite"
)

// reportStore is a temp store with the gateway's baseline schema and three
// reports, ids 1 to 3.
func reportStore(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "friction.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(storedb.Baseline()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO friction(project,area,text,created_at,status) VALUES
		('a','ci','slow',10,'new'),('a','tooling','broken',11,'planned'),('b','ci','slow',12,'new')`); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestPageReadsNewestFirstAndSaysWhenMoreFollow(t *testing.T) {
	db := reportStore(t)

	rows, more, err := Page(db, " WHERE f.id>0", nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].ID != 3 || rows[1].ID != 2 || !more {
		t.Fatalf("page = %+v, more %v", rows, more)
	}
	if rows[0].Project != "b" || rows[0].Area != "ci" || rows[0].Text != "slow" || rows[0].CreatedAt != 12 || rows[0].Status != "new" {
		t.Fatalf("row = %+v", rows[0])
	}
	if rows, more, err = Page(db, " WHERE f.id>0 AND f.project=?", []any{"a"}, 2); err != nil || len(rows) != 2 || more {
		t.Fatalf("last page = %+v, more %v, %v", rows, more, err)
	}
}

func TestCountsTakeUnreadFromTheStatusFilter(t *testing.T) {
	db := reportStore(t)
	for _, tc := range []struct {
		status string
		unread []int
	}{{"", []int{1, 1}}, {protocol.FrictionNew, []int{2, 1}}, {"planned", []int{0, 0}}} {
		got, err := Counts(db, " WHERE f.id>0", nil, tc.status)
		if err != nil {
			t.Fatal(err)
		}
		slices.SortFunc(got, func(a, b protocol.FrictionProjectCount) int { return b.Count - a.Count })
		want := []protocol.FrictionProjectCount{{Project: "a", Count: 2, Unread: tc.unread[0]}, {Project: "b", Count: 1, Unread: tc.unread[1]}}
		if !slices.Equal(got, want) {
			t.Errorf("status %q: counts = %+v, want %+v", tc.status, got, want)
		}
	}
}

func TestIDsReadOldestFirstAndKeepOnlyMatches(t *testing.T) {
	db := reportStore(t)

	ids, err := IDs(db, " WHERE f.area=?", []any{"ci"})
	if err != nil || !slices.Equal(ids, []int64{1, 3}) {
		t.Fatalf("ids = %v, %v", ids, err)
	}
	ids, err = IDsMatching(db, " WHERE f.id>0", nil, func(area, text string) bool { return area == "tooling" && text == "broken" })
	if err != nil || !slices.Equal(ids, []int64{2}) {
		t.Fatalf("matching ids = %v, %v", ids, err)
	}
}
