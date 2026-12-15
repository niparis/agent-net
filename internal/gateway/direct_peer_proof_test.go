package gateway

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestDirectPeerProof(t *testing.T) {
	path := os.Getenv("AGENT_NET_DIRECT_PROOF_MESSAGE")
	if path == "" {
		t.Skip("proof output not requested")
	}
	f := newCitedFixture(t)
	if _, err := f.s.db.Exec(`UPDATE sessions SET repo_project=CASE id WHEN ? THEN 'consumer' ELSE 'provider' END WHERE id IN (?,?)`, f.alice, f.alice, f.bob); err != nil {
		t.Fatal(err)
	}
	if err := f.s.SetEdge(protocol.Edge{From: "*", To: "provider", Kind: "depends", Rule: "ask"}, "owner"); err != nil {
		t.Fatal(err)
	}
	stored := f.store(t, f.alice, f.bob, "Please review this change.", "direct-proof")
	got := deliverThroughGateway(t, f, stored)
	if got.From != f.alice || got.To != f.bob || got.Body != "Please review this change." {
		t.Fatalf("delivery: %+v", got)
	}
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	t.Logf("step: send a request to bob with a legacy ask rule; received from alice: %s", got.Body)
}
