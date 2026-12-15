package gateway

import (
	"strings"
	"testing"
)

func TestLegacyWorkModeDoesNotReachTurn(t *testing.T) {
	r := newPlaceRig(t)
	legacyNodeSetting(t, r.s, "demo", "work_mode", "workers_code")
	if _, err := r.s.db.Exec(`INSERT INTO charter_values(level,scope,attr,value,updated_at,updated_by) VALUES('global','','work_mode','workers_code',0,'test')`); err != nil {
		t.Fatal(err)
	}
	got, err := r.s.contextText(r.member)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "Work mode") {
		t.Fatalf("legacy row reached turn: %s", got)
	}
}
