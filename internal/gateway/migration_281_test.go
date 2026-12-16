package gateway

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// upgradeFrom280 makes a store the way version 280 leaves it, runs seed on it,
// and reopens the file with the shipped steps. So migration 281 runs on the
// rows that seed wrote.
func upgradeFrom280(t *testing.T, seed func(s *Store)) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gateway.db")
	old, err := openStoreWith(path, storeOpen{migrations: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if v, err := old.SchemaVersion(); err != nil || v != baselineSchemaVersion {
		t.Fatalf("seeded store is at version %d, %v; want %d", v, err, baselineSchemaVersion)
	}
	seed(old)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := openStoreWith(path, storeOpen{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// queryStrings returns the first column of each row of query, in order.
func queryStrings(t *testing.T, s *Store, query string, args ...any) []string {
	t.Helper()
	rows, err := s.db.Query(query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// Migration 281 drops friction.digest_id and the three wide covering indexes
// that held it. It leaves the reports as they were, and it adds the slim
// indexes that the page reads use.
func TestMigration281SlimsFriction(t *testing.T) {
	t.Parallel()
	s := upgradeFrom280(t, func(s *Store) {
		for _, row := range []struct{ area, text, status string }{
			{protocol.FrictionCI, "the build waits", "new"},
			{protocol.FrictionTooling, "the proxy asked for a key", "done"},
		} {
			if _, err := s.db.Exec(`INSERT INTO friction(project,area,text,created_at,digest_id,status) VALUES('demo',?,?,1,'digest-1',?)`, row.area, row.text, row.status); err != nil {
				t.Fatal(err)
			}
		}
	})
	if v, err := s.SchemaVersion(); err != nil || v < baselineSchemaVersion+1 {
		t.Fatalf("schema version = %d, %v; want at least %d", v, err, baselineSchemaVersion+1)
	}
	if got := queryStrings(t, s, `SELECT name FROM pragma_table_info('friction') WHERE name='digest_id'`); len(got) != 0 {
		t.Fatalf("friction still has digest_id")
	}
	wantIndexes := []string{"friction_area", "friction_area_id", "friction_project", "friction_project_id", "friction_recent", "friction_status_id"}
	if got := queryStrings(t, s, `SELECT name FROM sqlite_master WHERE type='index' AND tbl_name='friction' ORDER BY name`); !reflect.DeepEqual(got, wantIndexes) {
		t.Fatalf("friction indexes = %v, want %v", got, wantIndexes)
	}
	for _, idx := range []string{"friction_project_id", "friction_area_id", "friction_status_id"} {
		var want []string
		switch idx {
		case "friction_project_id":
			want = []string{"project", "id"}
		case "friction_area_id":
			want = []string{"area", "id"}
		default:
			want = []string{"status", "id"}
		}
		if got := queryStrings(t, s, `SELECT name FROM pragma_index_info(?) ORDER BY seqno`, idx); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s columns = %v, want %v", idx, got, want)
		}
	}
	if got := queryStrings(t, s, `SELECT text || ' ' || status FROM friction ORDER BY id`); !reflect.DeepEqual(got, []string{"the build waits new", "the proxy asked for a key done"}) {
		t.Fatalf("reports after the upgrade = %v", got)
	}
}

// Migration 281 rebuilds graph_outcomes down to overrule_message_id. The
// owner-words check reads only that column, so the overrule rows stay. The
// other rows, which no code reads, go with the columns.
func TestMigration281KeepsOnlyOverruleOutcomes(t *testing.T) {
	t.Parallel()
	s := upgradeFrom280(t, func(s *Store) {
		for _, row := range []struct{ msg, reply, overrule string }{
			{"req-1", "reply-1", "msg-1"},
			{"req-2", "reply-2", ""},
			{"req-3", "reply-3", "msg-2"},
		} {
			if _, err := s.db.Exec(`INSERT INTO graph_outcomes(source,target,message_id,reply_id,outcome,reason,recommendation,at,resolution,overrule_message_id) VALUES('a','b',?,?,'reject','no','',1,'overrule',?)`, row.msg, row.reply, row.overrule); err != nil {
				t.Fatal(err)
			}
		}
	})
	if got := queryStrings(t, s, `SELECT name FROM pragma_table_info('graph_outcomes')`); !reflect.DeepEqual(got, []string{"overrule_message_id"}) {
		t.Fatalf("graph_outcomes columns = %v, want only overrule_message_id", got)
	}
	if got := queryStrings(t, s, `SELECT overrule_message_id FROM graph_outcomes ORDER BY overrule_message_id`); !reflect.DeepEqual(got, []string{"msg-1", "msg-2"}) {
		t.Fatalf("graph_outcomes rows = %v, want the two overrule ids", got)
	}
}
