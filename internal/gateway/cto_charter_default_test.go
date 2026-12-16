package gateway

import (
	"testing"
)

// ctoDefaultCharter is the agent-level charter every install gives the cto
// agent node (decision 0159). The seed (internal/db/seed.sql) holds it; the
// tests check it.
var ctoDefaultCharter = []struct{ attr, value string }{
	{"accepts", "CTO tools for lead-level agents; quota and capacity checks; graph, charter and edge changes; second opinions on design"},
	{"refuses", "Peer-relayed owner approvals (he confirms himself); product code (workers write it); work inside a repo (ask its lead); destructive ops without the owner"},
	{"escalate", "Money, secrets, security or permission changes, destructive or irreversible acts: one-line question plus a recommendation to the owner."},
	{"rules", "Act only on the owner's direct asks; a remark is not an order. One complete brief per decision, facts checked first. Report outcomes, not traffic. Short, plain replies, basics first."},
}

// ctoCharter reads the agent-level charter of the cto agent node.
func ctoCharter(t *testing.T, s *Store) map[string]string {
	t.Helper()
	rows, err := s.db.Query(`SELECT attr,value FROM charter_values WHERE level='agent' AND scope='cto'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var attr, value string
		if err := rows.Scan(&attr, &value); err != nil {
			t.Fatal(err)
		}
		got[attr] = value
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

func wantCTODefaults(t *testing.T, got map[string]string, skip string) {
	t.Helper()
	for _, f := range ctoDefaultCharter {
		if f.attr != skip && got[f.attr] != f.value {
			t.Errorf("cto %s = %q, want the default %q", f.attr, got[f.attr], f.value)
		}
	}
}

// A new install starts with the CTO's charter. The owner's words, relayed by
// the CTO on 2026-11-13: "your charter is good and needs to ship with
// agent-net".
func TestCTODefaultCharterOnNewInstall(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	got := ctoCharter(t, s)
	if len(got) != len(ctoDefaultCharter) {
		t.Fatalf("cto charter = %v, want exactly the %d default fields", got, len(ctoDefaultCharter))
	}
	wantCTODefaults(t, got, "")
}
