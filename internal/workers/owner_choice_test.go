package workers

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// The owner's own selection counts, the CTO's start without his words does
// not, and "auto" does not name a model.
func TestOwnerSaidAndModelNamed(t *testing.T) {
	owner := protocol.AgentView{Harness: "owner"}
	if !ownerSaid(protocol.WorkerStartFrame{}, owner) {
		t.Fatal("the owner's own start was not his")
	}
	if ownerSaid(protocol.WorkerStartFrame{FromCTO: true}, owner) {
		t.Fatal("the CTO's start without the owner's words was his")
	}
	if !ownerSaid(protocol.WorkerStartFrame{OwnerSelected: true}, protocol.AgentView{Harness: "cto"}) {
		t.Fatal("the caller's found owner words were not his")
	}
	if modelNamed(" auto ") || modelNamed("") || !modelNamed("gpt-6") {
		t.Fatal("modelNamed")
	}
}
