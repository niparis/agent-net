package gateway

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// Migration 277 removes the chief of staff (decision 0222). This is its place in
// the list after the baseline. The list is append-only, so it never moves.
const chiefRemovedMigrations = 16

// A gateway that had a chief loses its pin and its two settings. The session
// that was the chief stays an ordinary session, and the CTO pin stays.
func TestMigrationRemovesTheChief(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "gateway.db")
	s, err := openStoreWith(path, storeOpen{migrations: migrations[:chiefRemovedMigrations-1]})
	if err != nil {
		t.Fatal(err)
	}
	node, _, err := s.CreateNode("h1", "linux")
	if err != nil {
		t.Fatal(err)
	}
	chief, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "chief", Name: "chief of staff"})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO gateway_state(key,value,updated_at) VALUES('chief_session','s_chief',1),('chief_cleared','1',1),('cto_session','s_cto',1)`,
		`INSERT INTO setting_values(key,level,scope,value,revision) VALUES('chief.model','network','network','"claude"',1),('chief.brief_time','network','network','"08:00"',1),('merger.models','network','network','"codex"',1)`,
	} {
		mustExec(t, s, q)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = OpenStore(path)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	defer s.Close()
	keys := func(query string) []string {
		t.Helper()
		rows, err := s.db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				t.Fatal(err)
			}
			out = append(out, key)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got := keys(`SELECT key FROM gateway_state WHERE key LIKE 'chief%' OR key='cto_session' ORDER BY key`); !slices.Equal(got, []string{"cto_session"}) {
		t.Errorf("gateway_state = %v, want only the CTO pin", got)
	}
	if got := keys(`SELECT key FROM setting_values WHERE key IN ('chief.model','chief.brief_time','merger.models') ORDER BY key`); !slices.Equal(got, []string{"merger.models"}) {
		t.Errorf("settings = %v, want only merger.models", got)
	}
	if got := keys(`SELECT native_id FROM sessions WHERE id='` + chief + `'`); !slices.Equal(got, []string{"chief"}) {
		t.Errorf("the chief's session = %v, want it kept", got)
	}
}
