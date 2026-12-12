package daemon

import (
	"context"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// ownerValuesActor names the owner on his own path, the CTO on a CTO change,
// and the owner's words when the CTO quoted them. A missing actor must never
// be read as the CTO, or the owner's own writes would be refused.
func TestOwnerValuesActor(t *testing.T) {
	if got := ownerValuesActor(context.Background()); got != "owner" {
		t.Fatalf("owner path: %q", got)
	}
	cto := context.WithValue(context.Background(), ctoActorKey{}, "cto")
	if got := ownerValuesActor(cto); got != "cto" {
		t.Fatalf("CTO path: %q", got)
	}
	words := context.WithValue(cto, verifiedWordsKey{}, "change my worker providers")
	if got := ownerValuesActor(words); got != protocol.CTOOwnerWordsActor {
		t.Fatalf("CTO on the owner's words: %q", got)
	}
}
