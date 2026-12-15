package gateway

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestLeadSessionReadExposesCapacity(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	page, err := s.FindSessions(protocol.SessionsFindRequest{Project: "demo"})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("sessions: %+v %v", page, err)
	}
	row := page.Items[0]
	if !row.RepoLead || row.RepoAgentCount != 1 || row.AgentID != "demo" {
		t.Fatalf("row: %+v", row)
	}
}

func TestMaxUnboundReservationConsumedByNewSession(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	var node string
	if err := s.db.QueryRow(`SELECT node_id FROM sessions WHERE repo_id='demo'`).Scan(&node); err != nil {
		t.Fatal(err)
	}
	owner, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "owner", NativeID: protocol.OwnerNativeID})
	if err != nil {
		t.Fatal(err)
	}
	q := protocol.RepoStartReservation{Owner: owner, Ref: "first", Project: "demo", Harness: "codex"}
	out, err := s.ReserveRepoStart(node, q)
	if err != nil || !out.Reserved {
		t.Fatalf("reserve: %+v %v", out, err)
	}
	if _, err = s.UpsertSession(node, protocol.SessionInfo{Harness: "codex", NativeID: "new", Repo: protocol.RepoInfo{Project: "demo"}}); err != nil {
		t.Fatal(err)
	}
	q.Ref = "second"
	out, err = s.ReserveRepoStart(node, q)
	if err != nil || !out.Reserved {
		t.Fatalf("unbound counted twice: %+v %v", out, err)
	}
}
