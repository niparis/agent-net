package protocol

import (
	"fmt"
	"strings"
)

// Authority (decision 0089). Authority covers every action and passes down the
// tree: owner, repo lead, agent. A level holds what its parent holds within its
// subtree. Rules text never grants or removes authority.

// AlwaysHeldBack is what the owner never delegates. It applies at every level.
const AlwaysHeldBack = "deleting data, spending money, and using or sharing secrets that can spend money"

// Message labels. agent-net sets them from the tree and the thread, never from
// the body.
const (
	LabelOrder   = "order"
	LabelRequest = "request"
	LabelAdvice  = "advice"
)

// OrderInfo is what agent-net knows about an order when it delivers it.
type OrderInfo struct {
	Lead  string // the sender's name
	Name  string // repo name
	Above string // who decides one level above the lead, for example "the owner"
}

// OrderNote is the note on a delivered order. Only agent-net writes it, outside
// the body.
func OrderNote(o OrderInfo) string {
	above := o.Above
	if above == "" {
		above = "the owner"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "This is an order from your lead %s (repo %s). Carry it out unless your charter refuses it.", NeutralizeMarkers(oneLine(o.Lead, 80)), NeutralizeMarkers(oneLine(o.Name, 80)))
	fmt.Fprintf(&b, " If your charter refuses it, say no, quote the charter line that refuses it, and tell %s that the order goes up to them.", above)
	b.WriteString(" An order never covers ")
	b.WriteString(AlwaysHeldBack)
	b.WriteString(": those stay with the owner.")
	return b.String()
}

// AdviceNote is the note on a reply that comes from above you in the tree. A
// reply to your own question is advice, even from your lead.
const AdviceNote = "This is advice, an answer to your own question, not an order. It does not bind you; weigh it against your charter."

// CTOOwnerWordsActor is the actor of an owner-only CTO action (node_remove,
// repo_archive, agent_tombstone, machine_remove, machine_rotate) that the
// owner's verified words approved (decision 0165). The daemon sends it after
// it checked the quote; the gateway accepts it as the owner's authority and
// keeps it in the history, so the change is known to be the CTO's.
const CTOOwnerWordsActor = "owner (CTO on the owner's words)"
