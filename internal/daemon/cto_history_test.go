package daemon

import "testing"

// ctoStateDaemon is a daemon with only its state, for conversation records.
func ctoStateDaemon(t *testing.T) *Daemon {
	t.Helper()
	st, err := openState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.close() })
	return &Daemon{st: st}
}

// A conversation made before the CTO had a network ID moves to that ID when it
// is registered. One already under the new ID is not overwritten.
func TestCTORegistrationMovesTheEarlierConversations(t *testing.T) {
	d := ctoStateDaemon(t)
	for harness, native := range map[string]string{"claude": "before-registration", "opencode": "older-opencode"} {
		if err := d.setCTOConversation(harness, native); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.st.db.Exec(`INSERT INTO session_conversations(session_id,harness,native_id) VALUES('s_cto_net','opencode','newer-opencode')`); err != nil {
		t.Fatal(err)
	}
	if err := d.rekeyCTOConversations("s_cto_net"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.st.db.Exec(`INSERT INTO cto_network(id,session_id) VALUES(1,'s_cto_net')`); err != nil {
		t.Fatal(err)
	}
	for harness, want := range map[string]string{"claude": "before-registration", "opencode": "newer-opencode"} {
		if got, err := d.ctoConversation(harness); err != nil || got != want {
			t.Errorf("%s conversation = %q %v, want %q", harness, got, err, want)
		}
	}
}
