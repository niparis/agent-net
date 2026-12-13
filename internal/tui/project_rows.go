package tui

import (
	"sort"
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

// projectRows lists the known projects once per name and machine.
func (m Model) projectRows() []protocol.ProjectView {
	seen := map[string]bool{}
	var out []protocol.ProjectView
	for _, p := range m.snap.Projects {
		if p.Hostname == "" { // the machine list has it too
			for _, n := range m.snap.Nodes {
				if n.NodeID == p.NodeID {
					p.Hostname = n.Hostname
				}
			}
		}
		k := strings.ToLower(p.Name) + "\x00" + p.NodeID
		if !seen[k] {
			seen[k] = true
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if a, b := strings.ToLower(out[i].Name), strings.ToLower(out[j].Name); a != b {
			return a < b
		}
		return out[i].Hostname < out[j].Hostname
	})
	return out
}

// resolveProject splits "name" or "name@machine" and finds the machine that
// holds the project, when there is exactly one.
func (m Model) resolveProject(text string) (name, machine string, node *protocol.NodeView) {
	name, machine = splitProjectMachine(text)
	var hit *protocol.ProjectView
	n := 0
	for _, p := range m.projectRows() {
		if strings.EqualFold(p.Name, name) && (machine == "" || strings.EqualFold(p.Hostname, machine) || p.NodeID == machine) {
			hit = &p
			n++
		}
	}
	if n != 1 {
		return name, machine, nil
	}
	return name, hit.Hostname, m.nodeByIDOrHost(hit.NodeID)
}

// projectMatchNames lists the project names that contain text, for completion
// in the new-session form. A name on two machines is listed as name@machine.
func (m Model) projectMatchNames(text string) []string {
	rows := m.projectRows()
	machines := map[string]int{}
	for _, p := range rows {
		machines[strings.ToLower(p.Name)]++
	}
	text = strings.ToLower(strings.TrimSpace(text))
	var out []string
	for _, p := range rows {
		value := p.Name
		if machines[strings.ToLower(p.Name)] > 1 {
			value = p.Name + "@" + p.Hostname
		}
		if strings.Contains(strings.ToLower(value), text) {
			out = append(out, value)
		}
	}
	return out
}
