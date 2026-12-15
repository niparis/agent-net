package protocol_test

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/guidance"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// Assemble all agent-net text visible beside an auto-edge request. The
// receiver rule is in the trust note and, when it needs an approval, in the
// per-turn text too. Nothing contradicts it.
func TestDeliveredMergeRulesAgree(t *testing.T) {
	for _, authority := range []string{"full", "delegated", "ask"} {
		t.Run(authority, func(t *testing.T) {
			g := protocol.Graph{Nodes: []protocol.Node{{Name: "receiver", Charter: protocol.Charter{Purpose: "Receives requests."}, Settings: map[string]string{protocol.SettingMergeAuthority: authority}}}, Edges: []protocol.Edge{{From: "sender", To: "receiver", Kind: "depends", Rule: "auto"}}}
			merge := protocol.MergeRuleText(protocol.NodeRulesFor(g.Nodes[0].Settings).MergeAuthority, settings.Snapshot{}, "")
			// Delivery and context use the receiver setting supplied by the gateway.
			note := protocol.AuthorityNote(true, false, authority)
			delivery := strings.Join([]string{note, protocol.RelationText(g, "sender", "receiver"), protocol.NodeContext(g, "receiver"), guidance.Block(guidance.Other)}, "\n")
			if !strings.Contains(note, merge) {
				t.Errorf("delivery trust note lacks receiver merge rule %q: %s", merge, note)
			}
			// The per-turn text starts the rule as a sentence, so compare
			// without case.
			lower := strings.ToLower(delivery)
			for _, other := range []string{protocol.MergeFullText, protocol.MergeDelegatedText, protocol.MergeAskText} {
				if other != merge && strings.Contains(lower, strings.ToLower(other)) {
					t.Errorf("contradicting merge rule %q in delivery", other)
				}
			}
			want := 2
			if authority == "full" {
				want = 1
			}
			if got := strings.Count(lower, strings.ToLower(merge)); got != want {
				t.Errorf("receiver rule appears %d times, want %d: %s", got, want, delivery)
			}
			if strings.Contains(delivery, "or merging a pull request into the default branch") {
				t.Error("unconditional merge consent contradicts receiver settings")
			}
			if authority == "delegated" && (!strings.Contains(delivery, "agent_message_send") || !strings.Contains(merge, "above you in the tree")) {
				t.Error("delegated approval must name its source and delivery path")
			}
			// The guidance block states no merge rule of its own, so the notes'
			// receiver rule is the only one an agent sees.
			if b := guidance.Block(guidance.Other); strings.Contains(b, "merge") && !strings.Contains(b, "merge only when asked") {
				t.Errorf("guidance states its own merge rule: %s", b)
			}
		})
	}
}
