package gateway

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestRepoAgentRecordsFollowLegacyCreation(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	node, _, err := s.CreateNode("test", "linux")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.AddProjects(node, protocol.ProjectAdd{Projects: []protocol.ProjectEntry{{Name: "demo", Path: "/code/demo"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.AddArchitect("advisor", "owner"); err != nil {
		t.Fatal(err)
	}
	var owner, role string
	if err = s.db.QueryRow(`SELECT lead_agent_id FROM repos WHERE id='demo'`).Scan(&owner); err != nil || owner != "demo" {
		t.Fatalf("repo owner %q: %v", owner, err)
	}
	if err = s.db.QueryRow(`SELECT role FROM agents WHERE id='advisor' AND tombstone=0`).Scan(&role); err != nil || role != "architect" {
		t.Fatalf("architect role %q: %v", role, err)
	}
	if err = s.RemoveArchitect("advisor", "owner"); err != nil {
		t.Fatal(err)
	}
	var tombstone int
	if err = s.db.QueryRow(`SELECT tombstone FROM agents WHERE id='advisor'`).Scan(&tombstone); err != nil || tombstone != 1 {
		t.Fatalf("tombstone %d: %v", tombstone, err)
	}
}
