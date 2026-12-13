package tui

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/niparis/agent-net/internal/protocol"
)

type graphRemoval struct {
	question string
	nodes    []protocol.Node
}
type graphRemovedMsg struct {
	keys   []string
	failed []string
}

// graphProjection gives a same-name owner or lead its home repo even when
// it also serves other repos. Other pairs still require an unambiguous
// relationship in both directions. Names alone never establish identity.
func (m *Model) graphProjection() protocol.GraphView {
	v := m.mp.full
	v.Nodes = append([]protocol.Node(nil), v.Nodes...)
	kept := v.Nodes[:0]
	for _, n := range v.Nodes {
		if !m.mp.removed[n.Name] {
			kept = append(kept, n)
		}
	}
	v.Nodes = kept
	m.mp.merged = map[string]protocol.Node{}
	m.mp.aliases = map[string]string{}
	repos, agents := map[string]map[string]bool{}, map[string]map[string]bool{}
	kinds := map[string]string{}
	records := map[string]protocol.Node{}
	for _, n := range v.Nodes {
		records[n.Name] = n
		if n.Ref != nil {
			kinds[n.Name] = n.Ref.Kind
		}
	}
	pair := func(r, a string) {
		if kinds[r] != "repo" || kinds[a] != "agent" {
			return
		}
		if repos[r] == nil {
			repos[r] = map[string]bool{}
		}
		repos[r][a] = true
		if agents[a] == nil {
			agents[a] = map[string]bool{}
		}
		agents[a][r] = true
	}
	for _, n := range v.Nodes {
		if n.Ref != nil && n.Ref.Kind == "repo" {
			for _, ref := range []*protocol.GraphRef{n.Owner, n.Lead} {
				if ref != nil {
					pair(n.Name, graphRefKey(ref))
				}
			}
		}
	}
	for _, e := range v.Edges {
		if protocol.DeliveryEdgeStep(e.Kind) != "" {
			pair(e.To, e.From)
			pair(e.From, e.To)
		}
	}
	for _, a := range m.snap.Agents {
		if a.AgentID != "" {
			pair(firstNonEmpty(a.Repo.Project, a.Profile.Project), graphRefKey(&protocol.GraphRef{Kind: "agent", ID: a.AgentID}))
		}
	}
	// Prefer the owning agent, then the lead, when either shares the repo's
	// display name. A shared agent has one canonical home, chosen by stable ID
	// if more than one owning repo happens to have that same name.
	homes := map[string]string{}
	for _, n := range v.Nodes {
		if kinds[n.Name] != "repo" {
			continue
		}
		for _, ref := range []*protocol.GraphRef{n.Owner, n.Lead} {
			if ref == nil {
				continue
			}
			key := graphRefKey(ref)
			if kinds[key] != "agent" || !strings.EqualFold(m.graphName(n.Name), m.graphName(key)) {
				continue
			}
			if previous, ok := homes[key]; !ok || n.Name < previous {
				homes[key] = n.Name
			}
			break
		}
	}
	for r, as := range repos {
		if len(as) != 1 {
			continue
		}
		for a := range as {
			if home, ok := homes[a]; ok && home != r {
				continue
			}
			if len(agents[a]) == 1 {
				m.mp.aliases[a] = r
				for _, n := range v.Nodes {
					if n.Name == a {
						m.mp.merged[r] = n
						break
					}
				}
			}
		}
	}
	for agent, repo := range homes {
		m.mp.aliases[agent] = repo
		m.mp.merged[repo] = records[agent]
	}
	alias := func(key string) string {
		if a, ok := m.mp.aliases[key]; ok {
			return a
		}
		return key
	}
	out := protocol.GraphView{Changes: v.Changes}
	for _, n := range v.Nodes {
		if alias(n.Name) != n.Name {
			continue
		}
		if a, ok := m.mp.merged[n.Name]; ok {
			seen := map[string]bool{}
			n.Sessions = append([]protocol.GraphSession(nil), n.Sessions...)
			for _, s := range n.Sessions {
				seen[s.ID] = true
			}
			for _, s := range a.Sessions {
				if !seen[s.ID] {
					n.Sessions = append(n.Sessions, s)
				}
			}
			n.SessionCount = max(n.SessionCount, len(n.Sessions))
		}
		out.Nodes = append(out.Nodes, n)
	}
	seen := map[string]bool{}
	for _, e := range v.Edges {
		e.From, e.To = alias(e.From), alias(e.To)
		key := e.From + "\x01" + e.To + "\x01" + e.Kind + "\x01" + e.Mode + "\x01" + e.Rule
		if e.Kind != "governs" && !seen[key] {
			seen[key] = true
			out.Edges = append(out.Edges, e)
		}
	}
	return out
}

func (m Model) graphSessions(n protocol.Node) []protocol.AgentView {
	var out []protocol.AgentView
	if n.Name == protocol.CTONodeName {
		for _, a := range m.snap.Agents {
			if a.Harness == "cto" {
				out = append(out, a)
			}
		}
		return out
	}
	ids := map[string]bool{}
	for _, s := range n.Sessions {
		ids[s.ID] = true
	}
	merged := m.mp.merged[n.Name]
	for _, a := range m.snap.Agents {
		match := ids[a.SessionID]
		if n.Ref != nil {
			match = match || n.Ref.Kind == "repo" && firstNonEmpty(a.Repo.Project, a.Profile.Project) == n.Ref.ID || n.Ref.Kind == "agent" && a.AgentID == n.Ref.ID
		}
		if merged.Ref != nil {
			match = match || a.AgentID == merged.Ref.ID
		}
		if match {
			out = append(out, a)
		}
	}
	return out
}
func (m Model) graphDormant(n protocol.Node) bool {
	if n.Ref == nil || n.Ref.Kind != "repo" && n.Ref.Kind != "agent" {
		return false
	}
	if n.Active != nil && !*n.Active {
		return true
	}
	name := filepath.Base(m.graphName(n.Name))
	if name == "tmp" || strings.HasPrefix(name, "tmp.") || strings.HasSuffix(name, "-scratch-test") {
		return true
	}
	cutoff := m.now().Add(-30 * 24 * time.Hour).Unix()
	for _, a := range m.graphSessions(n) {
		if a.Online || a.LastActive >= cutoff {
			return false
		}
	}
	// Typed graph sessions are live even if the snapshot has not arrived yet.
	for _, s := range n.Sessions {
		if _, ok := m.agentByID(s.ID); !ok && s.Status != "offline" {
			return false
		}
	}
	return true
}
func (m Model) graphLiveRole(n protocol.Node) string {
	role := "offline"
	rank := func(s string) int {
		switch s {
		case "needs you":
			return 3
		case "busy":
			return 2
		case "idle":
			return 1
		}
		return 0
	}
	for _, a := range m.graphSessions(n) {
		if a.Online {
			s := a.Status
			if rank(s) == 0 {
				s = "idle"
			}
			if rank(s) > rank(role) {
				role = s
			}
		}
	}
	for _, s := range n.Sessions {
		if _, ok := m.agentByID(s.ID); !ok && rank(s.Status) > rank(role) {
			role = s.Status
		}
	}
	return role
}

// applyGraphView keeps the full merged graph for the list and its cards, and
// marks the dormant nodes the list hides until d shows them.
func (m *Model) applyGraphView() {
	full := m.graphProjection()
	m.mp.nodes, m.mp.edges = full.Nodes, full.Edges
	m.mp.dormant = map[string]bool{}
	for _, n := range full.Nodes {
		if m.graphDormant(n) {
			m.mp.dormant[n.Name] = true
		}
	}
	m.mapEnsureSelection()
}

func (m Model) startGraphRemoval(all bool) (Model, tea.Cmd) {
	name := m.mp.selected
	var nodes []protocol.Node
	for _, n := range m.mp.nodes {
		if m.mp.dormant[n.Name] && (all || n.Name == name) {
			nodes = append(nodes, n)
			if a, ok := m.mp.merged[n.Name]; ok {
				nodes = append(nodes, a)
			}
		}
	}
	if len(nodes) == 0 {
		if all {
			m.say("No dormant nodes to remove.")
		} else {
			m.say("Select a dormant repo or agent first.")
		}
		return m, nil
	}
	question := "Remove " + m.graphName(name) + " for good? It is archived and leaves the graph."
	if all {
		question = fmt.Sprintf("Remove all %d dormant for good?", len(m.mp.dormant))
	}
	// A home agent may own other repos in the batch. Archive every repo
	// before tombstoning agents so their remaining ownership cannot block it.
	sort.SliceStable(nodes, func(i, j int) bool { return nodes[i].Ref.Kind == "repo" && nodes[j].Ref.Kind != "repo" })
	m.mp.removal = &graphRemoval{question, nodes}
	return m, nil
}

type graphArchiveSource interface {
	ArchiveGraphNode(context.Context, protocol.GraphRef) error
}

func (m Model) graphRemovalKey(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	yes, no := confirmAnswer(k)
	if !yes && !no {
		return m, nil
	}
	r := m.mp.removal
	if r == nil {
		return m, nil
	}
	m.mp.removal = nil
	if no {
		return m, nil
	}
	src := m.src
	return m, func() tea.Msg {
		result := graphRemovedMsg{}
		s, ok := src.(graphArchiveSource)
		if !ok {
			result.failed = append(result.failed, "Removal needs a newer daemon.")
			return result
		}
		for _, n := range r.nodes {
			if n.Ref == nil {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), Timeout)
			err := s.ArchiveGraphNode(ctx, *n.Ref)
			cancel()
			if err != nil {
				result.failed = append(result.failed, sanitize(err.Error()))
			} else {
				result.keys = append(result.keys, n.Name)
			}
		}
		return result
	}
}
func (m Model) onGraphRemoved(r graphRemovedMsg) (Model, tea.Cmd) {
	if m.mp.removed == nil {
		m.mp.removed = map[string]bool{}
	}
	for _, key := range r.keys {
		m.mp.removed[key] = true
	}
	m.applyGraphView()
	text := fmt.Sprintf("Removed %d records for good.", len(r.keys))
	if len(r.failed) > 0 {
		text += " " + strings.Join(r.failed, "; ")
		m.fail(text)
	} else {
		m.say(text)
	}
	return m, nil
}

// graphDeliveryOwners is shared by the selected project and its details card.
func (m Model) graphDeliveryOwners(project string) []string {
	node, ok := m.mapNode(project)
	if !ok || node.Kind != "component" {
		return nil
	}
	owner := func(step string) string {
		source := ""
		for _, edge := range m.mp.edges {
			if edge.To == project && edge.Kind == protocol.DeliveryStepEdge(step) {
				source = edge.From
				if edge.FromRef != nil {
					source = edge.FromRef.ID
				}
			}
		}
		if source == "" {
			source = "/delivery/caller"
		}
		assignment := protocol.DeliveryOwnerFromSource(source)
		if assignment.Kind != protocol.OwnerMerger {
			name := assignment.Node
			if assignment.Kind == protocol.OwnerCaller {
				return "caller"
			}
			if name != "" {
				var sessions []string
				key := name
				if node.Ref != nil {
					key = graphRefKey(&protocol.GraphRef{Kind: "agent", ID: name})
				}
				if n, ok := m.mapNode(key); ok {
					for _, session := range n.Sessions {
						status := "offline"
						if a, ok := m.agentByID(session.ID); ok && a.Online {
							status = "online"
						}
						sessions = append(sessions, sanitize(firstNonEmpty(session.Name, session.ID))+" ("+status+")")
					}
				}
				sort.Strings(sessions)
				if len(sessions) > 0 {
					return strings.Join(sessions, ", ")
				}
				return m.graphName(key) + " (offline)"
			}
			return assignment.Kind
		}
		var mergers []string
		for _, a := range m.snap.Agents {
			if protocol.SessionType(a.Harness, a.Worker, a.Type) != "merger" || firstNonEmpty(a.Repo.Project, a.Profile.Project) != graphRecordID(node) {
				continue
			}
			status := "offline, tasks wait"
			if a.Online {
				status = "online"
			}
			name := firstNonEmpty(a.Profile.Name, m.graphName(project)+" merger")
			mergers = append(mergers, sanitize(name)+" ("+status+")")
		}
		sort.Strings(mergers)
		if len(mergers) == 0 {
			return m.graphName(project) + " merger (offline, tasks wait)"
		}
		return strings.Join(mergers, ", ")
	}
	steps := []string{protocol.StepAccept, protocol.StepTest, protocol.StepReview, protocol.StepMerge, protocol.StepRelease, protocol.StepVerify}
	var owners, labels []string
	for _, step := range steps {
		o := owner(step)
		found := -1
		for i := range owners {
			if owners[i] == o {
				found = i
				break
			}
		}
		if found < 0 {
			owners = append(owners, o)
			labels = append(labels, step)
		} else {
			labels[found] += ", " + step
		}
	}
	for i := range labels {
		labels[i] += ": " + owners[i]
	}
	return labels
}
