package gateway

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A graph edge assigns a step owner and reaches the settings snapshot.
func TestDeliveryGraphOwnerUpdatesSettingsSnapshot(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	if err := r.s.AddNode("reviewer", "owner"); err != nil {
		t.Fatal(err)
	}
	before, err := r.s.SettingsSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetEdge(protocol.Edge{From: "reviewer", To: "demo", Kind: "reviews"}, "owner"); err != nil {
		t.Fatal(err)
	}
	after, err := r.s.SettingsSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if after.Revision <= before.Revision || len(after.DeliveryAssignments) == 0 {
		t.Fatalf("assignment snapshot revision %d -> %d, assignments %+v", before.Revision, after.Revision, after.DeliveryAssignments)
	}
}

// The gateway resolves the same fixed pipeline for every repo, with only the
// graph assignments changing owners.
func TestDeliveryPipelineIsFixed(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	if err := r.s.AddNode("merger", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetEdge(protocol.Edge{From: "merger", To: "demo", Kind: "merges"}, "owner"); err != nil {
		t.Fatal(err)
	}
	p, err := r.s.deliveryPipeline("demo")
	if err != nil {
		t.Fatal(err)
	}
	merge, _ := p.Find(protocol.StepRef{Step: protocol.StepMerge})
	if merge.Owner != (protocol.StepOwner{Kind: protocol.OwnerNode, Node: "merger"}) {
		t.Fatalf("merge owner: %+v", merge.Owner)
	}
	if len(merge.Requires) != 2 || merge.Requires[0].Step != protocol.StepAccept || merge.Requires[1].Step != protocol.StepTest || merge.Requires[1].Fields[protocol.FieldSuite] != protocol.FieldAny {
		t.Fatalf("merge requirements: %+v", merge.Requires)
	}
}
