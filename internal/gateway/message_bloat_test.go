package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestFindSessionReturnsOneRow(t *testing.T) {
	s, c := newTestStore(t)
	ids := findFixture(t, s, c)
	page, err := s.FindSessions(protocol.SessionsFindRequest{Session: ids["s01"]})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || strings.Contains(string(raw), `"session":`) {
		t.Fatalf("duplicate session: %s", raw)
	}
}

func TestCompactHandbackDropsChecklist(t *testing.T) {
	notice := "[agent-net worker notice]\nstatus: done\nchange: ch_test\n\n" + protocol.ReportMarker + "\nworker report\n\n" + protocol.ChecklistMarker + " inspect\nReport the accept step of ch_test\n"
	step := "[agent-net step task]\nchange: ch_test\ncontract:\n  inspect"
	got, ok := compactHandback(step, notice)
	if !ok || !strings.Contains(got, "worker report") || !strings.Contains(got, "contract:") || strings.Contains(got, protocol.ChecklistMarker) || strings.Contains(got, "Report the accept step") {
		t.Fatalf("combined: %s", got)
	}
}
