package tui

import (
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

// hasPlace is true when the record sits in a repo, so the card has a place to
// show. A legacy free-form node has none.
func hasPlace(p protocol.NodePlace) bool {
	return p.Repo != ""
}

// nodePlace is the record's position in the authority tree (decision 0205).
// The gateway builds it from the same Repo data as the turn text.
func (m Model) nodePlace(n protocol.Node) protocol.NodePlace {
	if n.Place != nil {
		return *n.Place
	}
	return m.derivedPlace(n)
}

// derivedPlace reads a place from the typed graph for a gateway that does not
// send one. It uses the same repo records as the live read.
func (m Model) derivedPlace(n protocol.Node) protocol.NodePlace {
	var p protocol.NodePlace
	if n.Ref == nil {
		return p
	}
	ref := *n.Ref
	repo := ""
	if ref.Kind == "repo" {
		repo = ref.ID
	} else if ref.Kind == "agent" {
		for _, a := range m.snap.Agents {
			if a.AgentID == ref.ID {
				if name := firstNonEmpty(a.Repo.Project, a.Profile.Project); name != "" {
					repo = name
					break
				}
			}
		}
		if repo == "" {
			for _, r := range m.mp.full.Nodes {
				if r.Ref != nil && r.Ref.Kind == "repo" && r.Owner != nil && graphRefKey(r.Owner) == graphRefKey(&ref) {
					repo = r.Ref.ID
					break
				}
			}
		}
	}
	p.Repo = m.graphName(repo)
	if repo != "" {
		if r, ok := m.mapNode(graphRefKey(&protocol.GraphRef{Kind: "repo", ID: repo})); ok {
			p.RepoLead = m.refName(r.Lead)
		}
	}
	// The tree stores the parent, so the fallback no longer guesses one from
	// the repo lead. An older gateway sends none.
	switch n.ReportsTo {
	case "":
	case protocol.OrgRoot:
		p.ReportsTo = "the owner"
	case "cto":
		p.ReportsTo = "the CTO"
	default:
		p.ReportsTo = m.refName(&protocol.GraphRef{Kind: "agent", ID: n.ReportsTo})
	}
	return p
}

func (m Model) refName(ref *protocol.GraphRef) string {
	return m.graphLeadLabel(ref)
}

// placeLines lays out the place block.
func placeLines(p protocol.NodePlace, w int) []string {
	labelW := 10
	if w < 34 {
		labelW = 8
	}
	wrapLine := func(first bool, label, text string) []string {
		prefix := strings.Repeat(" ", labelW) + " "
		if first {
			prefix = sDim.Render(cell(label, labelW)) + " "
		}
		body := wrap(text, max(w-labelW-1, 8))
		if len(body) == 0 {
			body = []string{""}
		}
		out := []string{prefix + body[0]}
		for _, line := range body[1:] {
			out = append(out, strings.Repeat(" ", labelW+1)+line)
		}
		return out
	}
	var out []string
	if p.Repo != "" {
		text := "★ " + p.Repo
		if p.RepoLead != "" && p.RepoLead != p.Repo {
			text += " (" + p.RepoLead + ")"
		}
		if p.ReportsTo != "" {
			text += ", reports to " + p.ReportsTo
		}
		out = append(out, wrapLine(true, "repo lead", text)...)
	}
	return out
}

// charterSourceSuffix names the levels that set one effective charter field.
func charterSourceSuffix(c protocol.Charter, attr string) string {
	if c.Sources == nil {
		return ""
	}
	var levels []string
	seen := map[string]bool{}
	for _, s := range (*c.Sources)[attr] {
		if s.Level == "" || seen[s.Level] {
			continue
		}
		seen[s.Level] = true
		levels = append(levels, s.Level)
	}
	if len(levels) == 0 {
		return ""
	}
	return " (" + strings.Join(levels, ", ") + ")"
}
