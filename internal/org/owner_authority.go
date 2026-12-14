package org

import "github.com/niparis/agent-net/internal/protocol"

// ValidChangeActor accepts the actors an enrolled daemon supplies after its
// own owner checks: the owner, the CTO, and the CTO on the owner's verified
// words for an owner-only action (decision 0165).
func ValidChangeActor(actor string) bool {
	return actor == "owner" || actor == "cto" || actor == protocol.CTOOwnerWordsActor
}

// ValidToolOwner says the owner's agent id belongs to an online owner session
// on the node that sent the frame.
func (c *Coordinator) ValidToolOwner(nodeID, id string) bool {
	if id == "" || c.store == nil {
		return false
	}
	a, ok, err := c.store.agent(id)
	return err == nil && ok && a.NodeID == nodeID && a.Harness == protocol.OwnerHarness && a.Online
}
