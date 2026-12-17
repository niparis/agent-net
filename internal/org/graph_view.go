package org

import (
	"context"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// VisibleGraph hides inactive implicit nodes from owner-facing graph reads.
func (s *Store) VisibleGraph(all bool) (protocol.Graph, error) {
	return s.VisibleGraphRead(all)
}

func (s *Store) VisibleGraphRead(all bool) (protocol.Graph, error) {
	g, err := s.Graph()
	if err != nil {
		return g, err
	}
	if all {
		if err := s.EnsureCTONode(&g); err != nil {
			return g, err
		}
		return s.GraphContext(g)
	}
	names, err := s.q().VisibleProjects(context.Background(), s.now().Add(-7*24*time.Hour).UnixNano())
	if err != nil {
		return g, err
	}
	keep := map[string]bool{}
	for _, name := range names {
		keep[name] = true
	}
	nodes := make([]protocol.Node, 0, len(g.Nodes))
	for _, n := range g.Nodes {
		if keep[n.Name] {
			nodes = append(nodes, n)
		}
	}
	g.Nodes = nodes
	if err := s.EnsureCTONode(&g); err != nil {
		return g, err
	}
	return s.GraphContext(g)
}

// EnsureCTONode adds the fixed CTO node before the graph context is attached,
// so its live session lands on that node. The CTO has no editable charter.
func (s *Store) EnsureCTONode(g *protocol.Graph) error {
	id, err := s.ctoSessionID()
	if err != nil || id == "" {
		return err
	}
	for i := range g.Nodes {
		if g.Nodes[i].Name == protocol.CTONodeName {
			g.Nodes[i].Kind = "cto"
			return nil
		}
	}
	g.Nodes = append(g.Nodes, protocol.Node{Name: protocol.CTONodeName, Kind: "cto"})
	return nil
}

// GraphContext supplies the registered and observed locations and online sessions.
func (s *Store) GraphContext(g protocol.Graph) (protocol.Graph, error) {
	projects, err := s.projectLocations("")
	if err != nil {
		return g, err
	}
	// Only stored fields are used here, so the delegation, charter and
	// pending work of a full agent view is not done.
	agents, err := s.agentsBase(protocol.QueryAgents{OnlineOnly: true, IncludeOwners: true})
	if err != nil {
		return g, err
	}
	byName := make(map[string]*protocol.Node, len(g.Nodes))
	for i := range g.Nodes {
		if g.Nodes[i].Kind == "component" || g.Nodes[i].Kind == "cto" {
			byName[g.Nodes[i].Name] = &g.Nodes[i]
		}
	}
	for _, p := range projects {
		if n := byName[p.Name]; n != nil {
			n.Locations = append(n.Locations, protocol.GraphLocation{Machine: p.Hostname, Path: p.Path})
		}
	}
	for _, a := range agents {
		name := a.Repo.Project
		if a.Harness == "cto" {
			name = protocol.CTONodeName
		}
		n := byName[name]
		if n == nil {
			continue
		}
		n.SessionCount++
		if len(n.Sessions) < 5 {
			name := a.Profile.Name
			if name == "" {
				name = a.Title
			}
			n.Sessions = append(n.Sessions, protocol.GraphSession{ID: a.SessionID, Name: name, Machine: a.Hostname, Status: protocol.StatusText(a.Status)})
		}
	}
	return g, nil
}
