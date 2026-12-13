package gateway

import "testing"

// typedStore is a store past the typed graph cutover, with two sessions.
func typedStore(t testing.TB) *Store {
	t.Helper()
	s, _ := newTestStore(t)
	graphSessions(t, s, "demo", "other")
	if _, err := s.db.Exec(`INSERT OR REPLACE INTO gateway_state(key,value,updated_at) VALUES('graph_ref_gate','1',0)`); err != nil {
		t.Fatal(err)
	}
	if err := s.loadGraphRefs(); err != nil {
		t.Fatal(err)
	}
	return s
}
