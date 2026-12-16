package gateway

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A process row names the session that owns it. The machine reports the
// harness title it discovered, which stays behind a rename, so the gateway
// names the session from its own record (decision 0024).
func TestMachineProcessRowsNameASessionByItsCurrentName(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	node, _, _ := s.CreateNode("box", "linux")
	id := shopSession(t, s, node, "n1")
	if _, err := s.RenameSession(id, "agent-net lead"); err != nil {
		t.Fatal(err)
	}
	g := &Gateway{store: s}
	rows := []protocol.MachineProcRow{
		{PID: 1, OwnerKind: protocol.ProcOwnerSession, Owner: "harness", OwnerID: id},
		{PID: 2, OwnerKind: protocol.ProcOwnerWorker, Owner: "worker title", OwnerID: "w_1"},
	}
	g.nameSessionOwners(rows)
	if rows[0].Owner != "agent-net lead" {
		t.Fatalf("session owner: %+v", rows[0])
	}
	if rows[1].Owner != "worker title" {
		t.Fatalf("a worker keeps its title: %+v", rows[1])
	}
	t.Logf("process 1 owner = %q, the current agent-net name", rows[0].Owner)
}
