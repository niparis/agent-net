package gateway

import (
	"path/filepath"
	"testing"
)

// The merger_removed trigger wrote a settings revision into the history table.
// It now bumps the gateway_state row that every settings read uses.
func TestMergerRemovedBumpsTheSettingsRevision(t *testing.T) {
	t.Parallel()
	s, err := openStore(filepath.Join(t.TempDir(), "gateway.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.db.Exec(`INSERT INTO repos(id,display_name,created_at,updated_at,merger_session) VALUES('demo','demo',1,1,'s_merger')`); err != nil {
		t.Fatal(err)
	}
	revision := func() string {
		var v string
		if err := s.db.QueryRow(`SELECT COALESCE((SELECT value FROM gateway_state WHERE key='settings_revision'),'')`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := revision()
	if _, err := s.db.Exec(`UPDATE repos SET merger_session='' WHERE id='demo'`); err != nil {
		t.Fatalf("removing the merger: %v", err)
	}
	if after := revision(); after == before || after != "1" {
		t.Fatalf("settings_revision = %q after the merger left (was %q), want 1", after, before)
	}
}
