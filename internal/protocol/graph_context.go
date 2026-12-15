package protocol

import (
	"fmt"
	"strings"
)

// Charter context (decision 0022). A session speaks for the node of its
// project. It gets a short text: its charter, its steps and the names of its
// neighbours. A worker's brief gets the whole charter.

// charterSet tells whether a node has any charter at all.
func charterSet(c Charter) bool {
	return c.Purpose != ""
}

// CharterBrief is the whole charter, for a worker's brief. Empty when the node
// has no charter.
func CharterBrief(n Node) string {
	if !charterSet(n.Charter) {
		return ""
	}
	return fmt.Sprintf("Charter of %s\npurpose: %s", n.Name, n.Charter.Purpose)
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
	return NodeContextForMember(g, name, "")
}

// NodeContextForMember is NodeContext for a session that is a member of a repo
// with a lead: memberOf names that lead, and the steps tell the session to hand
// its branch to that lead, who merges.
//
// The text is short on purpose: the charter on one line, the
// work mode and the steps. Neighbours stay out of every turn;
// agent_graph_read gives them when they are needed.
func NodeContextForMember(g Graph, name, memberOf string) string {
	node := nodeNamed(g, name)
	if node == nil {
		return ""
	}
	var lines []string
	if node.Charter.Purpose != "" {
		lines = append(lines, "Charter: purpose: "+node.Charter.Purpose)
	}
	var steps []string
	if memberOf != "" {
		steps = append(steps, "Hand your branch to your lead, "+memberOf+", who merges.")
	}
	steps = append(steps, DeliveryAssignmentRules(g, name)...)
	if len(steps) > 0 {
		lines = append(lines, "Steps: "+strings.Join(steps, " "))
	}
	if len(lines) == 0 {
		return ""
	}
	return fmt.Sprintf("[agent-net] Your charter for %s, from agent-net:\n", node.Name) + strings.Join(lines, "\n")
}

// DeliveryProjectOwners describes the assigned owners of a project's steps.
// It is also included in worker briefs, whose workers cannot own a step.
func DeliveryProjectOwners(g Graph, project string) string {
	return strings.Join(deliveryProjectLines(g, project), "\n")
}

// deliveryProjectLines is one sentence per owner of a project's steps, in edge
// order: "merger owns merge, release after merge and test for your project."
func deliveryProjectLines(g Graph, project string) []string {
	groups := groupDeliverySteps(g, func(e Edge) (string, bool) {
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
	return lines
}

// deliveryGroup holds the step labels that one owner or one target holds, in
// edge order.
type deliveryGroup struct {
	key    string
	labels []string
}

// groupDeliverySteps reads the delivery edges of a graph. keyOf says whether an
// edge counts and who holds its step. Steps come back grouped by key, in the
// order each key first appears.
func groupDeliverySteps(g Graph, keyOf func(Edge) (string, bool)) []deliveryGroup {
	var groups []deliveryGroup
	index := map[string]int{}
	for _, edge := range g.Edges {
		step := DeliveryEdgeStep(edge.Kind)
		if step == "" {
			continue
		}
		key, ok := keyOf(edge)
		if !ok {
			continue
		}
		label := DeliveryEdgeRef(edge.Kind).String()
		i, seen := index[key]
		if !seen {
			i = len(groups)
			index[key] = i
			groups = append(groups, deliveryGroup{key: key})
		}
		groups[i].labels = append(groups[i].labels, label)
	}
	return groups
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
// target.
func DeliveryAssignmentRules(g Graph, name string) []string {
	lines := deliveryProjectLines(g, name)
	targets := groupDeliverySteps(g, func(e Edge) (string, bool) {
		return e.To, e.From == name
	})
	for _, target := range targets {
		lines = append(lines, fmt.Sprintf("You own %s for %s.", joinAnd(target.labels), target.key))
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
