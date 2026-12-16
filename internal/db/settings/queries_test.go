package settings

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	storedb "github.com/niparis/agent-net/internal/db"
	_ "modernc.org/sqlite"
)

// newTestDB opens a temp store with the gateway's baseline schema, so the
// statements run against the real tables and never the real setup.
func newTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(storedb.Baseline()); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestSettingValuesReadsAddressesInOrder(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.Exec(`INSERT INTO setting_values(key,level,scope,item,value,revision) VALUES
		('b.key','network','network','','1',1),('a.key','network','network','','2',1)`); err != nil {
		t.Fatal(err)
	}

	rows, err := New(db).SettingValues(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Key != "a.key" || rows[1].Key != "b.key" {
		t.Fatalf("keys out of order: %+v", rows)
	}
}

func TestUpsertSettingValueReplacesTheValue(t *testing.T) {
	db := newTestDB(t)
	q := New(db)
	ctx := context.Background()
	for _, v := range []UpsertSettingValueParams{
		{Key: "k", Level: "network", Scope: "network", Value: `"old"`, Revision: 1},
		{Key: "k", Level: "network", Scope: "network", Value: `"new"`, Revision: 2},
	} {
		if err := q.UpsertSettingValue(ctx, v); err != nil {
			t.Fatal(err)
		}
	}

	rows, err := q.SettingValues(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Value != `"new"` {
		t.Fatalf("want one row holding the second value, got %+v", rows)
	}
}

func TestRepoLeadsByReadsTheLeadExpression(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.Exec(`INSERT INTO repos(id,display_name,created_at,updated_at,lead_agent_id) VALUES
		('r1','r1',0,0,'a1'),('r2','r2',0,0,NULL)`); err != nil {
		t.Fatal(err)
	}

	got, err := RepoLeadsBy(context.Background(), db, "COALESCE(lead_agent_id,'')")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["r1"] != "a1" {
		t.Fatalf("want only r1 led by a1, got %v", got)
	}
}

func TestNetworkOwnerValueIsNoRowsWhenUnset(t *testing.T) {
	db := newTestDB(t)

	_, err := New(db).NetworkOwnerValue(context.Background(), "owner.missing")
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("want sql.ErrNoRows for an owner value never set, got %v", err)
	}
}

func TestCTOSessionIDIsEmptyUntilOneIsRegistered(t *testing.T) {
	db := newTestDB(t)
	if id, err := CTOSessionID(db); err != nil || id != "" {
		t.Fatalf("unset = %q, %v; want empty", id, err)
	}
	if _, err := db.Exec(`INSERT INTO gateway_state(key,value,updated_at) VALUES('cto_session','s_cto',0)`); err != nil {
		t.Fatal(err)
	}
	if id, err := CTOSessionID(db); err != nil || id != "s_cto" {
		t.Fatalf("set = %q, %v; want s_cto", id, err)
	}
}
