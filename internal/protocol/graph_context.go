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
	return c.Purpose != "" || c.Maturity != "" || c.Accepts != "" || c.Refuses != "" ||
		c.FeatureRequests != "" || c.Escalate != "" || c.MaturityNote != "" || c.Rules != "" || WorkModeLine(c) != ""
}

// CharterBrief is the whole charter, for a worker's brief. Empty when the node
// has no charter.
func CharterBrief(n Node) string { return CharterBriefWithSettings(n, settings.Snapshot{}) }
func CharterBriefWithSettings(n Node, snap settings.Snapshot) string {
	if !charterSet(n.Charter) && NodeDefaultsWithSettings(n.Charter.Maturity, n.Settings, snap, n.Name).RulesText() == "" {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Charter of %s\n", n.Name)
	for _, a := range []struct{ name, value string }{
		{"purpose", n.Charter.Purpose},
		{"maturity", n.Charter.Maturity},
		{"accepts", n.Charter.Accepts},
		{"refuses", n.Charter.Refuses},
		{"feature_requests", n.Charter.FeatureRequests},
		{"escalate", n.Charter.Escalate},
		{"maturity_note", n.Charter.MaturityNote},
		{"rules", n.Charter.Rules},
	} {
		if a.value != "" {
			fmt.Fprintf(&b, "%s: %s\n", a.name, a.value)
		}
	}
	d := NodeDefaultsWithSettings(n.Charter.Maturity, n.Settings, snap, n.Name)
	if rules := d.RulesText(); rules != "" {
		b.WriteString(rules + "\n")
		b.WriteString(d.ConsumerText() + "\n")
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

// hasConsumers tells whether some other node depends on this one.
func hasConsumers(g Graph, name string) bool {
	for _, e := range g.Edges {
		if e.Kind == "depends" && e.To == name && e.From != name {
			return true
		}
	}
	return false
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
// member of a repo with a lead: memberOf names that lead, and the merge rule
// reads "hand your branch to your lead" instead of the repo's merge line.
//
// The text is short on purpose (decision 0205): the charter on one line, the
// work mode, the steps and the neighbours by name. A neighbour's own charter
// is read with agent_graph_read when it is needed.
func NodeContextForMember(g Graph, name string, snap settings.Snapshot, memberOf string) string {
	node := nodeNamed(g, name)
	if node == nil {
		return ""
	}
	var fields []string
	for _, a := range []struct{ name, value string }{
		{"purpose", node.Charter.Purpose},
		{"maturity", node.Charter.Maturity},
		{"maturity_note", node.Charter.MaturityNote},
		{"rules", node.Charter.Rules},
		{"feature_requests", node.Charter.FeatureRequests},
		{"accepts", node.Charter.Accepts},
		{"refuses", node.Charter.Refuses},
		{"escalate", node.Charter.Escalate},
	} {
		if a.value != "" {
			fields = append(fields, a.name+": "+a.value)
		}
	}
	var lines []string
	if len(fields) > 0 {
		lines = append(lines, "Charter: "+strings.Join(fields, " | "))
	}
	if line := WorkModeLine(node.Charter); line != "" {
		lines = append(lines, line)
	}
	d := NodeDefaultsWithSettings(node.Charter.Maturity, node.Settings, snap, node.Name)
	var steps []string
	if rules := d.RulesTextFor(memberOf); rules != "" {
		steps = append(steps, rules+".")
	}
	if assignments := DeliveryAssignmentRules(g, name); assignments != "" {
		steps = append(steps, strings.Split(assignments, "\n")...)
	}
	// A deployer applies the target's rule, not its own (0022).
	for _, e := range g.Edges {
		if (e.Kind != "deploys" && e.Kind != "delivery_deploys") || e.From != name {
			continue
		}
		if target := nodeNamed(g, e.To); target != nil {
			if rules := NodeDefaultsWithSettings(target.Charter.Maturity, target.Settings, snap, target.Name).RulesText(); rules != "" {
				steps = append(steps, fmt.Sprintf("You deploy %s; its %s.", target.Name, rules))
			} else {
				steps = append(steps, fmt.Sprintf("You deploy %s; its deploys follow the brief.", target.Name))
			}
		}
	}
	if len(steps) > 0 {
		lines = append(lines, "Steps: "+strings.Join(steps, " "))
	}
	var uses, usedBy []string
	for _, e := range g.Edges {
		if e.Kind != "depends" || e.From == e.To {
			continue
		}
		switch name {
		case e.From:
			uses = append(uses, e.To)
		case e.To:
			usedBy = append(usedBy, e.From)
		}
	}
	var neighbours []string
	if len(uses) > 0 {
		neighbours = append(neighbours, "you depend on "+strings.Join(uses, ", "))
	}
	if len(usedBy) > 0 {
		line := strings.Join(usedBy, ", ") + " depend on you"
		if len(usedBy) == 1 {
			line = usedBy[0] + " depends on you"
		}
		if d.RulesText() != "" {
			line += "; " + d.ConsumerText()
		}
		neighbours = append(neighbours, line)
	}
	if len(neighbours) > 0 {
		lines = append(lines, "Neighbours: "+strings.Join(neighbours, "; ")+".")
	}
	if len(lines) == 0 {
		return ""
	}
	return fmt.Sprintf("[agent-net] Your charter for %s, from agent-net:\n", node.Name) + strings.Join(lines, "\n")
}

// DeliveryProjectOwners describes the assigned owners of a project's steps.
// It is also included in worker briefs, whose workers cannot own a step.
func DeliveryProjectOwners(g Graph, project string) string {
	// One sentence per owner, steps in edge order: "merger owns merge,
	// release after merge and test for your project."
	var owners []string
	steps := map[string][]string{}
	var approvals []string
	for _, edge := range g.Edges {
		step := DeliveryEdgeStep(edge.Kind)
		if step == "" || edge.Kind == "deploys" || edge.To != project {
			continue
		}
		label := DeliveryEdgeRef(edge.Kind).String()
		if DeliveryOwnerFromSource(edge.From).Kind == OwnerNone {
			continue
		}
		owner := edge.From
		if assignment := DeliveryOwnerFromSource(edge.From); assignment.Kind != OwnerNode {
			owner = assignment.String()
		}
		if step == StepApprove {
			approvals = append(approvals, fmt.Sprintf("%s is assigned %s for your project, subject to the approval rule.", owner, label))
			continue
		}
		if _, seen := steps[owner]; !seen {
			owners = append(owners, owner)
		}
		steps[owner] = append(steps[owner], label)
	}
	var lines []string
	for _, owner := range owners {
		lines = append(lines, fmt.Sprintf("%s owns %s for your project.", owner, joinAnd(steps[owner])))
	}
	return strings.Join(append(lines, approvals...), "\n")
}

// joinAnd joins words as "a, b and c".
func joinAnd(words []string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

// DeliveryAssignmentRules describes delivery assignments that concern a node.
func DeliveryAssignmentRules(g Graph, name string) string {
	var lines []string
	if project := DeliveryProjectOwners(g, name); project != "" {
		lines = append(lines, project)
	}
	var targets []string
	owned := map[string][]string{}
	var approvals []string
	for _, edge := range g.Edges {
		step := DeliveryEdgeStep(edge.Kind)
		if step == "" || edge.Kind == "deploys" || edge.From != name {
			continue
		}
		label := DeliveryEdgeRef(edge.Kind).String()
		if step == StepApprove {
			approvals = append(approvals, fmt.Sprintf("You are assigned %s for %s, subject to its approval rule.", label, edge.To))
			continue
		}
		if _, seen := owned[edge.To]; !seen {
			targets = append(targets, edge.To)
		}
		owned[edge.To] = append(owned[edge.To], label)
	}
	for _, target := range targets {
		lines = append(lines, fmt.Sprintf("You own %s for %s.", joinAnd(owned[target]), target))
	}
	return strings.Join(append(lines, approvals...), "\n")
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

// WorkerDeployApprovalRules carries the target's written deploy rule into a
// worker brief, including for a deployer with no charter of its own.
func WorkerDeployApprovalRules(g Graph, name string) string {
	return WorkerDeployApprovalRulesWithSettings(g, name, settings.Snapshot{})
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
		defaults := NodeDefaultsWithSettings(target.Charter.Maturity, target.Settings, snap, target.Name)
		if defaults.DeployRule == DeployOwner || defaults.DeployRule == ShorthandCustom {
			lines = append(lines, fmt.Sprintf("You deploy %s: %s.", target.Name, defaults.DeployText()))
		}
	}
	return strings.Join(lines, "\n")
}
