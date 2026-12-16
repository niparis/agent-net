package org

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	dborg "github.com/niparis/agent-net/internal/db/org"
	"github.com/niparis/agent-net/internal/protocol"
)

// The persisted gate is loaded at startup. Frame checks never need a database
// connection. A gateway turns it on when it starts (EnableGraphRefs).
func (s *Store) GraphRefsEnabled() (bool, error) { return s.graphRefsOn.Load(), nil }

func (s *Store) LoadGraphRefs() error {
	on, err := GraphRefGateOn(s.db)
	if err != nil {
		return err
	}
	s.graphRefsOn.Store(on)
	return nil
}

// EnableGraphRefs turns the typed Graph on for a database that does not have
// it yet: a new one. Every live database has had it on since v0.5.185.
func (s *Store) EnableGraphRefs() error {
	if s.graphRefsOn.Load() {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = StateSet(tx, graphRefGateKey, "1", s.now().UnixNano()); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.graphRefsOn.Store(true)
	return nil
}

func (s *Store) RequireGraphRefs() error {
	on, err := s.GraphRefsEnabled()
	if err != nil {
		return err
	}
	if !on {
		return reject("typed Graph cutover is waiting for all machines to upgrade")
	}
	return nil
}

// GraphForRef returns a typed neighbourhood, including same-ID Repo and Agent
// records only when an edge actually connects them. Nil selects every record.
func (s *Store) GraphForRef(ref *protocol.GraphRef) (protocol.Graph, error) {
	if err := s.RequireGraphRefs(); err != nil {
		return protocol.Graph{}, err
	}
	return s.graphForRef(ref, false)
}

// GraphForRefWithPlaces is GraphForRef with each record's place in the
// authority tree attached. The owner's Graph asks for it; other readers do not
// pay for it.
func (s *Store) GraphForRefWithPlaces(ref *protocol.GraphRef, places bool) (protocol.Graph, error) {
	if err := s.RequireGraphRefs(); err != nil {
		return protocol.Graph{}, err
	}
	return s.graphForRef(ref, places)
}

func (s *Store) graphForRef(ref *protocol.GraphRef, places bool) (protocol.Graph, error) {
	return s.graphForRefRecords(ref, places)
}

func (s *Store) graphForRefRecords(ref *protocol.GraphRef, places bool) (protocol.Graph, error) {
	if ref != nil {
		if err := ref.Validate(); err != nil {
			return protocol.Graph{}, err
		}
		if ref.Kind == "special" {
			return protocol.Graph{}, reject("special endpoint is not a graph record")
		}
	}
	legacy, err := s.Graph()
	if err != nil {
		return legacy, err
	}
	repos, agents, err := s.RepoAgents()
	if err != nil {
		return protocol.Graph{}, err
	}
	g := protocol.Graph{Nodes: []protocol.Node{}, Edges: []protocol.Edge{}}
	for _, table := range []string{"repos", "agents"} {
		// An archived agent keeps its name, so a new bot may reuse it.
		dups, err := dborg.DuplicateNames(s.db, table)
		if err != nil {
			return g, err
		}
		for _, d := range dups {
			g.Warnings = append(g.Warnings, fmt.Sprintf("duplicate %s display name %q: %s; rename these records", table, d.Name, d.IDs))
		}
	}
	byLegacy := map[string]protocol.Node{}
	for _, n := range legacy.Nodes {
		byLegacy[n.Name] = n
	}
	tops, err := dborg.RepoTops(s.db)
	if err != nil {
		return g, err
	}
	pins, err := dborg.AgentLeadPins(s.db)
	if err != nil {
		return g, err
	}
	for _, r := range repos {
		if r.Archived {
			continue
		}
		n := byLegacy[r.ID]
		n.Name, n.Kind, n.CreatedAt = r.DisplayName, "repo", r.CreatedAt
		n.Charter = protocol.Charter{}
		n.Ref = &protocol.GraphRef{Kind: "repo", ID: r.ID}
		if r.OwnerAgentID != nil {
			n.Owner = &protocol.GraphRef{Kind: "agent", ID: *r.OwnerAgentID}
		}
		if lead := tops[r.ID]; lead != "" {
			if session := pins[lead]; session != "" {
				n.Lead = &protocol.GraphRef{Kind: "session", ID: session}
			} else {
				n.Lead = &protocol.GraphRef{Kind: "agent", ID: lead}
			}
		}
		limit, err := s.RepoAgentLimit(r.ID)
		if err != nil {
			return g, err
		}
		n.AgentCount = limit.AgentCount
		g.Nodes = append(g.Nodes, n)
	}
	for _, a := range agents {
		if a.Tombstone {
			continue
		}
		n := protocol.Node{Name: a.DisplayName, Kind: "agent", Role: a.Role, CreatedAt: a.CreatedAt, Ref: &protocol.GraphRef{Kind: "agent", ID: a.ID}}
		g.Nodes = append(g.Nodes, n)
	}
	byRef := map[protocol.GraphRef]*protocol.Node{}
	for i := range g.Nodes {
		byRef[*g.Nodes[i].Ref] = &g.Nodes[i]
	}
	for _, level := range []string{"repo", "agent"} {
		rows, err := s.q().CharterValuesByLevel(context.Background(), level)
		if err != nil {
			return g, err
		}
		for _, row := range rows {
			if n := byRef[protocol.GraphRef{Kind: level, ID: row.Scope}]; n != nil {
				b, _ := json.Marshal(map[string]string{row.Attr: row.Value})
				if err = json.Unmarshal(b, &n.Charter); err != nil {
					return g, err
				}
			}
		}
	}
	if err = s.applyEffectiveCharters(&g); err != nil {
		return g, err
	}

	edges, err := s.q().TypedEdges(context.Background())
	if err != nil {
		return g, err
	}
	for _, row := range edges {
		var e protocol.Edge
		var f, t protocol.GraphRef
		e.From, e.To, e.Kind, e.Mode, e.Rule, f.Kind, t.Kind = row.Source, row.Target, row.Kind, row.Mode, row.Rule, row.SourceKind, row.TargetKind
		f.ID, t.ID = e.From, e.To
		if e.From == "*" {
			f.Kind = "special"
		}
		if f.ID == protocol.CTONodeName && f.Kind == "agent" {
			f.ID = "cto"
		}
		if t.ID == protocol.CTONodeName && t.Kind == "agent" {
			t.ID = "cto"
		}
		e.FromRef, e.ToRef = &f, &t
		if (f.Kind != "special" && byRef[f] == nil) || byRef[t] == nil {
			return g, reject("unresolved typed edge %s -> %s (%s)", e.From, e.To, e.Kind)
		}
		g.Edges = append(g.Edges, e)
	}
	if err = s.addBotGraph(&g, byRef); err != nil {
		return g, err
	}
	projects, err := s.projects("")
	if err != nil {
		return g, err
	}
	for _, p := range projects {
		if n := byRef[protocol.GraphRef{Kind: "repo", ID: p.Name}]; n != nil {
			n.Locations = append(n.Locations, protocol.GraphLocation{Machine: p.Hostname, Path: p.Path})
		}
	}
	sessions, err := s.agents(protocol.QueryAgents{OnlineOnly: true, IncludeOwners: true})
	if err != nil {
		return g, err
	}
	for _, a := range sessions {
		if n := byRef[protocol.GraphRef{Kind: "agent", ID: a.AgentID}]; n != nil {
			n.SessionCount++
			if len(n.Sessions) < 5 {
				name := a.Profile.Name
				if name == "" {
					name = a.Title
				}
				n.Sessions = append(n.Sessions, protocol.GraphSession{ID: a.SessionID, Name: name, Machine: a.Hostname, Status: protocol.StatusText(a.Status), Online: a.Online})
			}
		}
	}
	if err = s.AddOrgTree(byRef); err != nil {
		return g, err
	}
	if places {
		idx, err := s.BuildPlaceIndex(repos, agents)
		if err != nil {
			return g, err
		}
		for i := range g.Nodes {
			n := &g.Nodes[i]
			if n.Ref == nil {
				continue
			}
			repo, agent := "", ""
			switch n.Ref.Kind {
			case "repo":
				repo = n.Ref.ID
			case "agent":
				agent = n.Ref.ID
			}
			if place, ok := idx.place(*n.Ref, repo, agent); ok {
				n.Place = &place
			}
		}
	}
	if ref == nil {
		return g, nil
	}
	out := protocol.Graph{Nodes: []protocol.Node{}, Edges: []protocol.Edge{}}
	keep := map[protocol.GraphRef]bool{*ref: true}
	if byRef[*ref] == nil {
		return out, nil
	}
	for _, e := range g.Edges {
		if protocol.RefMatches(e.FromRef, ref) || protocol.RefMatches(e.ToRef, ref) {
			out.Edges = append(out.Edges, e)
			keep[*e.FromRef] = true
			keep[*e.ToRef] = true
		}
	}
	for _, n := range g.Nodes {
		if keep[*n.Ref] {
			out.Nodes = append(out.Nodes, n)
		}
	}
	return out, nil
}

func ValidateEdgeRefs(e protocol.Edge) error {
	if e.FromRef == nil && e.ToRef == nil {
		return nil
	}
	if e.FromRef == nil || e.ToRef == nil {
		return reject("both edge endpoints must be typed")
	}
	f, t := e.EndpointKinds()
	if e.From == "*" {
		f = "special"
	}
	if e.FromRef.Kind != f || e.ToRef.Kind != t || e.FromRef.ID != e.From || e.ToRef.ID != e.To {
		return reject("endpoint kinds do not match %s", e.Kind)
	}
	return nil
}

// SetRefCharter preserves classification and owner approval in the mutation
// transaction. Role text cannot grant authority.
func (s *Store) SetRefCharter(ref protocol.GraphRef, attr, value, actor string, validate bool) error {
	err := s.setRefCharter(ref, attr, value, actor, validate)
	if validate {
		return err
	}
	return s.charterWrote(err)
}

func (s *Store) setRefCharter(ref protocol.GraphRef, attr, value, actor string, validate bool) error {
	if err := s.RequireGraphRefs(); err != nil {
		return err
	}
	if err := ref.Validate(); err != nil {
		return err
	}
	if ref.Kind == "repo" {
		exists, err := s.q().RepoLive(context.Background(), ref.ID)
		if err != nil {
			return err
		}
		if !exists {
			return reject("unknown repo")
		}
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = setCharterKindTx(tx, ref.ID, attr, value, actor, s.now().UnixNano()); err != nil {
			return err
		}
		if validate {
			return nil
		}
		return tx.Commit()
	}
	if ref.Kind != "agent" {
		return reject("charter requires repo or agent")
	}
	if strings.TrimSpace(actor) == "" {
		return reject("actor required")
	}
	if _, err := protocol.CleanCharterValue(attr, value); err != nil {
		return err
	}
	live, err := s.q().AgentLive(context.Background(), ref.ID)
	if err != nil {
		return err
	}
	if !live {
		return fmt.Errorf("unknown agent")
	}
	if validate {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		return setAgentCharterTx(tx, ref.ID, attr, value, actor, s.now().UnixNano())
	}
	return s.SetAgentCharter(ref.ID, attr, value, actor)
}

func LegacyRefEdge(e protocol.Edge) protocol.Edge {
	// The org tree is new, so it keys the CTO by its Agent ID, not by the
	// legacy graph node name.
	if e.Kind == protocol.EdgeReportsTo {
		for _, end := range []*string{&e.From, &e.To} {
			if *end == protocol.CTONodeName {
				*end = "cto"
			}
		}
		e.FromRef, e.ToRef = nil, nil
		return e
	}
	if e.FromRef != nil && e.FromRef.Kind == "agent" && e.FromRef.ID == "cto" {
		e.From = protocol.CTONodeName
	}
	if e.ToRef != nil && e.ToRef.Kind == "agent" && e.ToRef.ID == "cto" {
		e.To = protocol.CTONodeName
	}
	e.FromRef, e.ToRef = nil, nil
	return e
}

func typedEdge(e *protocol.Edge) {
	f, t := e.EndpointKinds()
	if e.From == "*" {
		f = "special"
	}
	e.FromRef = &protocol.GraphRef{Kind: f, ID: e.From}
	e.ToRef = &protocol.GraphRef{Kind: t, ID: e.To}
	if f == "agent" && e.From == protocol.CTONodeName {
		e.FromRef.ID = "cto"
	}
	if t == "agent" && e.To == protocol.CTONodeName {
		e.ToRef.ID = "cto"
	}
}

// SetNodeGraphRefs records every hello, including a downgraded daemon's report.
// The version it reports is stored by SetNodeHello, in nodes.version, from the
// same hello.
func (s *Store) SetNodeGraphRefs(node, version string, supported bool) error {
	supported = supported && s.isReleaseVersion(version)
	return s.q().SetNodeGraphRefs(context.Background(), dborg.SetNodeGraphRefsParams{Supported: int64(BoolInt(supported)), ID: node})
}

// EnableTypedGraph is called once when the gateway process starts. Tests that
// build a gateway with New leave the Graph as the database has it.
func (c *Coordinator) EnableTypedGraph() error { return c.store.EnableGraphRefs() }

// GraphFrameAllowed refuses a Graph frame from a daemon that did not report
// typed Graph support, once the typed Graph is on.
func (s *Store) GraphFrameAllowed(supported bool, typ string) error {
	on, err := s.GraphRefsEnabled()
	if err != nil || !on || typ == "hello" {
		return err
	}
	if !supported {
		// Legacy and development daemons still need normal traffic, including
		// upgrades. Do not let them use Graph operations whose identities may
		// be ambiguous after the typed cutover.
		for _, prefix := range []string{"graph.", "charter.", "edge."} {
			if strings.HasPrefix(typ, prefix) {
				return reject("upgrade required: daemon must report typed Graph support in hello")
			}
		}
		switch typ {
		case "lead.set", "scope.set", "scope.remove", "query.graph", "node.add", "node.remove", "repo.create", "repo.archive", "agent.create", "agent.tombstone":
			return reject("upgrade required: daemon must report typed Graph support in hello")
		}
	}
	return nil
}
