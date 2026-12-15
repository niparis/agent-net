package protocol

import (
	"fmt"
	"strings"

	"github.com/niparis/agent-net/internal/settings"
)

// Charter context (decision 0022). A session speaks for the node of its
// project. It gets a short text: its charter, its steps and the names of its
// neighbours. A worker's brief gets the whole charter.

// charterSet tells whether a node has any charter at all.
func charterSet(c Charter) bool {
	return c.Purpose != "" || c.Accepts != "" || c.Refuses != "" ||
		c.FeatureRequests != "" || c.Escalate != "" || c.Rules != ""
}

// CharterBrief is the whole charter, for a worker's brief. Empty when the node
// has no charter.
func CharterBrief(n Node) string {
	if !charterSet(n.Charter) {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Charter of %s\n", n.Name)
	for _, a := range []struct{ name, value string }{
		{"purpose", n.Charter.Purpose},
		{"accepts", n.Charter.Accepts},
		{"refuses", n.Charter.Refuses},
		{"feature_requests", n.Charter.FeatureRequests},
		{"escalate", n.Charter.Escalate},
		{"rules", n.Charter.Rules},
	} {
		if a.value != "" {
			fmt.Fprintf(&b, "%s: %s\n", a.name, a.value)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// nodeNamed returns the node with this name from a graph, or nil.
func nodeNamed(g Graph, name string) *Node {
	for i := range g.Nodes {
		if g.Nodes[i].Name == name {
			return &g.Nodes[i]
		}
	}
	return nil
}

// NodeContext is the short text a session of the node gets every turn. It is
// empty when the node is unknown or has no charter.
func NodeContext(g Graph, name string) string {
	return NodeContextWithSettings(g, name, settings.Snapshot{})
}
func NodeContextWithSettings(g Graph, name string, snap settings.Snapshot) string {
	return NodeContextForMember(g, name, snap, "")
}

// NodeContextForMember is NodeContextWithSettings for a session that is a
// member of a repo with a lead: memberOf names that lead, and the steps tell
// the session to hand its branch to that lead, who merges.
//
// The text is short on purpose: the charter on one line, the
// work mode and the steps. Neighbours, feature_requests and escalate stay out
// of every turn; agent_graph_read gives them when they are needed.
func NodeContextForMember(g Graph, name string, snap settings.Snapshot, memberOf string) string {
	node := nodeNamed(g, name)
	if node == nil {
		return ""
	}
	var fields []string
	for _, a := range []struct{ name, value string }{
		{"purpose", node.Charter.Purpose},
		{"rules", node.Charter.Rules},
		{"accepts", node.Charter.Accepts},
		{"refuses", node.Charter.Refuses},
	} {
		if a.value != "" {
			fields = append(fields, a.name+": "+a.value)
		}
	}
	var lines []string
	if len(fields) > 0 {
		lines = append(lines, "Charter: "+strings.Join(fields, " | "))
	}
	var steps []string
	// Only a rule that needs an approval is named: an agent that merges or
	// deploys without it goes around the owner's gate. The default rules stay
	// out of every turn.
	rules := NodeRulesWithSettings(node.Settings, snap, node.Name)
	if memberOf != "" {
		steps = append(steps, "Hand your branch to your lead, "+memberOf+", who merges.")
	} else if rules.MergeAuthority != MergeFull {
		steps = append(steps, sentence(MergeRuleText(rules.MergeAuthority, snap, node.Name)))
	}
	if rules.DeployRule != DeployBrief {
		steps = append(steps, sentence(DeployRuleText(rules.DeployRule, snap, node.Name)))
	}
	steps = append(steps, DeliveryAssignmentRules(g, name)...)
	// A deployer applies the target's rule, not its own (0022).
	for _, e := range g.Edges {
		if (e.Kind != "deploys" && e.Kind != "delivery_deploys") || e.From != name {
			continue
		}
		if target := nodeNamed(g, e.To); target != nil {
			rule := NodeRulesWithSettings(target.Settings, snap, target.Name).DeployRule
			steps = append(steps, fmt.Sprintf("You deploy %s: %s.", target.Name, DeployRuleText(rule, snap, target.Name)))
		}
	}
	if len(steps) > 0 {
		lines = append(lines, "Steps: "+strings.Join(steps, " "))
	}
	if len(lines) == 0 {
		return ""
	}
	return fmt.Sprintf("[agent-net] Your charter for %s, from agent-net:\n", node.Name) + strings.Join(lines, "\n")
}

// sentence makes a rule text a sentence of its own.
func sentence(text string) string {
	if text == "" {
		return ""
	}
	return strings.ToUpper(text[:1]) + text[1:] + "."
}

// DeliveryProjectOwners describes the assigned owners of a project's steps.
// It is also included in worker briefs, whose workers cannot own a step.
func DeliveryProjectOwners(g Graph, project string) string {
	return strings.Join(deliveryProjectLines(g, project), "\n")
}

// deliveryProjectLines is one sentence per owner of a project's steps, in edge
// order, then one sentence per approval: "merger owns merge, release after
// merge and test for your project."
func deliveryProjectLines(g Graph, project string) []string {
	groups, approvals := groupDeliverySteps(g, func(e Edge) (string, bool) {
		if e.To != project {
			return "", false
		}
		assignment := DeliveryOwnerFromSource(e.From)
		switch {
		case assignment.Kind == OwnerNone:
			return "", false
		case assignment.Kind != OwnerNode:
			return assignment.String(), true
		}
		return e.From, true
	})
	var lines []string
	for _, owner := range groups {
		lines = append(lines, fmt.Sprintf("%s owns %s for your project.", owner.key, joinAnd(owner.labels)))
	}
	for _, a := range approvals {
		lines = append(lines, fmt.Sprintf("%s is assigned %s for your project, subject to the approval rule.", a.key, a.label))
	}
	return lines
}

// deliveryGroup holds the step labels that one owner or one target holds, in
// edge order.
type deliveryGroup struct {
	key    string
	labels []string
}

// deliveryApproval is one approval step, kept apart because it reads as a
// sentence of its own.
type deliveryApproval struct{ key, label string }

// groupDeliverySteps reads the delivery edges of a graph. keyOf says whether an
// edge counts and who holds its step. Steps come back grouped by key, in the
// order each key first appears.
func groupDeliverySteps(g Graph, keyOf func(Edge) (string, bool)) ([]deliveryGroup, []deliveryApproval) {
	var groups []deliveryGroup
	var approvals []deliveryApproval
	index := map[string]int{}
	for _, edge := range g.Edges {
		step := DeliveryEdgeStep(edge.Kind)
		if step == "" || edge.Kind == "deploys" {
			continue
		}
		key, ok := keyOf(edge)
		if !ok {
			continue
		}
		label := DeliveryEdgeRef(edge.Kind).String()
		if step == StepApprove {
			approvals = append(approvals, deliveryApproval{key, label})
			continue
		}
		i, seen := index[key]
		if !seen {
			i = len(groups)
			index[key] = i
			groups = append(groups, deliveryGroup{key: key})
		}
		groups[i].labels = append(groups[i].labels, label)
	}
	return groups, approvals
}

// joinAnd joins words as "a, b and c".
func joinAnd(words []string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

// DeliveryAssignmentRules describes the delivery steps that concern a node, one
// sentence each: the steps of its own project, then the steps it holds for each
// target, then its approvals.
func DeliveryAssignmentRules(g Graph, name string) []string {
	lines := deliveryProjectLines(g, name)
	targets, approvals := groupDeliverySteps(g, func(e Edge) (string, bool) {
		return e.To, e.From == name
	})
	for _, target := range targets {
		lines = append(lines, fmt.Sprintf("You own %s for %s.", joinAnd(target.labels), target.key))
	}
	for _, a := range approvals {
		lines = append(lines, fmt.Sprintf("You are assigned %s for %s, subject to its approval rule.", a.label, a.key))
	}
	return lines
}

// RelationText says how the sender's node relates to the recipient's node, for
// the line the gateway adds after a delivered request. Empty when there is no
// pair of distinct nodes, or when no edge says anything.
func RelationText(g Graph, from, to string) string {
	if from == "" || to == "" || from == to {
		return ""
	}
	for _, e := range g.Edges {
		if e.From != from || e.To != to {
			continue
		}
		switch e.Kind {
		case "depends":
			return fmt.Sprintf("[agent-net] Relationship: %s is a consumer of your node %s (it depends on you).", from, to)
		}
	}
	return fmt.Sprintf("[agent-net] Relationship: no graph relation between %s and your node %s.", from, to)
}

func WorkerDeployApprovalRulesWithSettings(g Graph, name string, snap settings.Snapshot) string {
	var lines []string
	for _, edge := range g.Edges {
		if (edge.Kind != "deploys" && edge.Kind != "delivery_deploys") || edge.From != name {
			continue
		}
		target := nodeNamed(g, edge.To)
		if target == nil {
			continue
		}
		rule := NodeRulesWithSettings(target.Settings, snap, target.Name).DeployRule
		if rule == DeployOwner || rule == ShorthandCustom {
			lines = append(lines, fmt.Sprintf("You deploy %s: %s.", target.Name, DeployRuleText(rule, snap, target.Name)))
		}
	}
	return strings.Join(lines, "\n")
}
