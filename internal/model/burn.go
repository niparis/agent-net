package model

import "github.com/niparis/agent-net/internal/protocol"

// ProviderBurnHold is the read-only burn reading for one provider: whether one
// more worker would run its quota out before the window resets. Gate runs the
// same check on a candidate. The prices view shows the answer without choosing
// a model, and it reads here so that only this package calls the check.
func ProviderBurnHold(q *protocol.Quotas, provider string) (string, bool) {
	return protocol.QuotaBurnHold(q, provider, "")
}
