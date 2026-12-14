package org

import (
	"strconv"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// GraphView reads the component graph for the map. With an empty project it
// returns every node; with a project it returns that node, the nodes on an
// edge with it and those edges. Changes are the newest per node, so a node's
// history is always there, however busy the rest of the graph is.
func (s *Store) GraphView(project string, historyPerNode int) (protocol.GraphView, error) {
	return s.graphView(project, historyPerNode, false)
}

// GraphViewAll is GraphView for the owner's map: all also shows the inactive
// nodes and the sessions behind them.
func (s *Store) GraphViewAll(project string, historyPerNode int, all bool) (protocol.GraphView, error) {
	return s.graphView(project, historyPerNode, all)
}

func (s *Store) graphView(project string, historyPerNode int, all bool) (protocol.GraphView, error) {
	out := protocol.GraphView{Nodes: []protocol.Node{}, Edges: []protocol.Edge{}, Changes: []protocol.CharterChange{}}
	g, err := s.VisibleGraph(all)
	if err != nil {
		return out, err
	}
	if project == "" {
		out.Nodes, out.Edges = g.Nodes, g.Edges
	} else {
		keep := map[string]bool{}
		for _, n := range g.Nodes {
			if n.Name == project {
				keep[n.Name] = true
			}
		}
		if !keep[project] {
			return out, nil // an unknown project is an empty neighbourhood
		}
		for _, e := range g.Edges {
			if e.From == project || e.To == project {
				keep[e.From], keep[e.To] = true, true
				out.Edges = append(out.Edges, e)
			}
		}
		for _, n := range g.Nodes {
			if keep[n.Name] {
				out.Nodes = append(out.Nodes, n)
			}
		}
	}
	if historyPerNode <= 0 {
		historyPerNode = protocol.GraphHistoryPerNode
	}
	if historyPerNode > 100 {
		historyPerNode = 100
	}
	want := map[string]bool{}
	for _, n := range out.Nodes {
		want[n.Name] = true
	}
	rows, err := s.db.Query(`SELECT id,node,attr,old_value,new_value,at,actor FROM (
		SELECT id,node,attr,old_value,new_value,at,actor,
		       ROW_NUMBER() OVER (PARTITION BY node ORDER BY id DESC) AS rn
		FROM graph_history WHERE type='charter' OR (type='agent_charter' AND node IN (SELECT id FROM agents WHERE role='architect' AND tombstone=0))
	) WHERE rn<=? ORDER BY id DESC`, historyPerNode)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var h protocol.CharterChange
		if err := rows.Scan(&h.ID, &h.Node, &h.Attr, &h.OldValue, &h.NewValue, &h.At, &h.By); err != nil {
			return out, err
		}
		if want[h.Node] {
			out.Changes = append(out.Changes, h)
		}
	}
	return out, rows.Err()
}

// VisibleTables are the tables VisibleGraph reads: the graph, the nodes it
// keeps, the sessions that keep a project visible (whole rows: their online flag
// and last_seen are read), the CTO session (gateway_state) and the agent rows
// that GraphContext adds (agentListTables). Keep it equal to those queries (see
// readThrough).
var VisibleTables = TableUnion(GraphTables, agentListTables, []string{"sessions"})

// VisibleGraph hides inactive implicit nodes from owner-facing graph reads. The
// read is kept until one of VisibleTables is written, and never past the second
// it was read in: the sessions that keep a project visible are seen for seven
// days. Each caller gets a copy.
func (s *Store) VisibleGraph(all bool) (protocol.Graph, error) {
	v, err := s.readThrough("visible|"+strconv.FormatBool(all), VisibleTables, true, func() (any, error) { return s.VisibleGraphRead(all) })
	if err != nil {
		return protocol.Graph{}, err
	}
	return CopyOf(v.(protocol.Graph)), nil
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
	rows, err := s.db.Query(`SELECT id FROM agents WHERE role='architect' AND tombstone=0 UNION SELECT name FROM projects WHERE graph_excluded<>1 UNION SELECT scope FROM charter_values WHERE level='repo' AND value<>'' UNION SELECT source FROM graph_edges WHERE kind<>'reports_to' UNION SELECT target FROM graph_edges WHERE kind<>'reports_to' UNION SELECT repo_project FROM sessions WHERE archived_at=0 AND repo_project<>'' AND (online=1 OR last_seen>=?)`, s.now().Add(-7*24*time.Hour).UnixNano())
	if err != nil {
		return g, err
	}
	defer rows.Close()
	keep := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return g, err
		}
		keep[name] = true
	}
	if err := rows.Err(); err != nil {
		return g, err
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

// HandleGraphView answers "query.graph" from a machine's daemon.
func (c *Coordinator) HandleGraphView(raw []byte) (any, error) {
	p, err := Decode[protocol.QueryGraph](raw)
	if err != nil {
		return nil, reject("bad query.graph")
	}
	if p.Typed || p.Ref != nil || (p.AutoTyped && c.store.graphRefsOn.Load()) {
		graph, err := c.store.GraphForRefWithPlaces(p.Ref, p.Places)
		if err != nil {
			return nil, err
		}
		out := protocol.GraphView{Nodes: graph.Nodes, Edges: graph.Edges, Warnings: graph.Warnings, Changes: []protocol.CharterChange{}}
		for _, n := range graph.Nodes {
			if n.Ref == nil || (n.Ref.Kind != "repo" && n.Ref.Kind != "agent") {
				continue
			}
			history, err := c.store.RefCharterHistory(*n.Ref, protocol.GraphHistoryPerNode)
			if err != nil {
				return nil, err
			}
			out.Changes = append(out.Changes, history...)
		}
		return out, nil
	}
	return c.store.GraphViewAll(p.Project, protocol.GraphHistoryPerNode, p.All)
}
