package org

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	dborg "github.com/niparis/agent-net/internal/db/org"
	"github.com/niparis/agent-net/internal/protocol"
)

// The org is a three-level pyramid (decision 0205), computed on read:
//
//   - the CTO sits under the owner;
//   - the lead Agent of each live Repo sits under the CTO;
//   - a merger sits under the lead of its Repo;
//   - any other Agent sits under the lead of the Repo it works in, or under
//     the CTO when it works in no Repo with a lead.
//
// Stored reports_to edges place nobody: they are labels.

// AgentParentsQ computes the parent of every live Agent.
func AgentParentsQ(q Querier) (map[string]string, error) {
	agents, err := dborg.LiveAgents(q)
	if err != nil {
		return nil, err
	}
	repoLead := map[string]string{}
	leadsRepo := map[string]bool{}
	repos, err := dborg.RepoLeads(q)
	if err != nil {
		return nil, err
	}
	for _, r := range repos {
		repoLead[r.ID] = r.Lead
		if r.Lead != "" && !r.Archived {
			leadsRepo[r.Lead] = true
		}
	}

	mergerRepo, err := dborg.MergerRepos(q)
	if err != nil {
		return nil, err
	}
	scoped, err := dborg.MergeScopes(q)
	if err != nil {
		return nil, err
	}
	for agent, repo := range scoped {
		if mergerRepo[agent] == "" {
			mergerRepo[agent] = repo
		}
	}

	// The Repo an Agent works in gives its lead. Each session sits under its
	// own Repo's lead (decision 0205); an Agent with sessions in several Repos
	// takes the Repo of its most recently active session, online first, so
	// the Graph shows the lead of the session in use. That session's Repo
	// decides even when it has no lead: the Agent then sits under the CTO.
	workLead := map[string]string{}
	decided := map[string]bool{}
	sessions, err := dborg.SessionWorkRepos(q)
	if err != nil {
		return nil, err
	}
	for _, s := range sessions {
		if decided[s.Agent] {
			continue
		}
		decided[s.Agent] = true
		if lead := repoLead[s.Repo]; lead != "" && lead != s.Agent && leadsRepo[lead] {
			workLead[s.Agent] = lead
		}
	}

	parents := make(map[string]string, len(agents))
	for _, a := range agents {
		switch {
		case a.ID == "cto":
			parents[a.ID] = protocol.OrgRoot
		case a.Role == "merger":
			repo := mergerRepo[a.ID]
			if repo == "" && strings.HasSuffix(a.ID, "-merger") {
				repo = strings.TrimSuffix(a.ID, "-merger")
			}
			if lead := repoLead[repo]; lead != "" && lead != a.ID {
				parents[a.ID] = lead
			}
		case leadsRepo[a.ID]:
			parents[a.ID] = "cto"
		case workLead[a.ID] != "":
			parents[a.ID] = workLead[a.ID]
		default:
			parents[a.ID] = "cto"
		}
	}
	return parents, nil
}

// BindMergerAgentTx gives a project's merger session its own Agent, role
// merger, under the Repo's top Agent. Its ID has no space, as Agent IDs are
// used in scope refs and command arguments; the name keeps the session's. The merger then never runs as the
// Repo's Agent, so it is never taken for the Repo lead.
func BindMergerAgentTx(tx *sql.Tx, project, session string, now int64) error {
	agent := project + "-merger"
	q := dborg.New(tx)
	if err := q.UpsertMergerAgent(context.Background(), dborg.UpsertMergerAgentParams{ID: agent, DisplayName: project + " merger", CreatedAt: now, UpdatedAt: now}); err != nil {
		return err
	}
	return q.SetSessionAgent(context.Background(), dborg.SetSessionAgentParams{AgentID: sql.NullString{String: agent, Valid: true}, ID: session})
}

// setAgentLeadSessionTx makes session the lead session of agent. The session
// that led before is stood down, so its messages go to the new lead. Its
// workers keep it as their caller: the daemon that runs them holds the caller
// and reports it on every sync, so only a replace, which tells that daemon,
// moves them.
func (s *Store) SetAgentLeadSessionTx(q ReadWriter, agent, session string) error {
	previous, err := dborg.AgentLeadPinValue(q, agent)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if previous != session {
		if err := StandDownTx(q, previous, StoodDownLead, session); err != nil {
			return err
		}
		if err := ClearStoodDownTx(q, session); err != nil {
			return err
		}
	}
	return dborg.SetAgentLeadSession(q, agent, session)
}

// StoredEdge reads an edge back as stored, with typed endpoints.
func (s *Store) StoredEdge(e protocol.Edge) (protocol.Edge, error) {
	e = LegacyRefEdge(e)
	row, err := s.q().EdgeModeRule(context.Background(), dborg.EdgeModeRuleParams{Source: e.From, Target: e.To, Kind: e.Kind})
	if err != nil {
		return e, err
	}
	e.Mode, e.Rule = row.Mode, row.Rule
	typedEdge(&e)
	return e, nil
}

// StoredLead reads the lead of a Repo, or an Agent's own row, back as
// stored: the lead Agent and its lead session.
func (s *Store) StoredLead(ref protocol.GraphRef) (protocol.LeadSetResult, error) {
	out := protocol.LeadSetResult{OK: true, Ref: ref}
	var agent, session sql.NullString
	var err error
	switch ref.Kind {
	case "repo":
		agent, session, err = dborg.RepoLeadAndSession(s.db, ref.ID)
	default:
		agent = sql.NullString{String: ref.ID, Valid: true}
		session, err = s.q().AgentLeadSessionLive(context.Background(), ref.ID)
	}
	out.Agent, out.LeadSession = agent.String, session.String
	return out, err
}

// OrgSessionNameSQL names session x the way the graph lists a session: its
// name, else its harness title.
const OrgSessionNameSQL = dborg.OrgSessionNameSQL

// addOrgTree puts the org tree on the Agent nodes of a typed read: the
// parent, the lead session, who started each listed session, and the
// scopes. It reads each table once, whatever the number of Agents.
func (s *Store) AddOrgTree(byRef map[protocol.GraphRef]*protocol.Node) error {
	agent := func(id string) *protocol.Node { return byRef[protocol.GraphRef{Kind: "agent", ID: id}] }
	parents, err := AgentParentsQ(s.db)
	if err != nil {
		return err
	}
	for id, parent := range parents {
		if n := agent(id); n != nil {
			n.ReportsTo = parent
		}
	}
	leads, err := dborg.AgentLeadSessions(s.db)
	if err != nil {
		return err
	}
	for _, row := range leads {
		lead := protocol.GraphSession{ID: row.Session.String, Name: row.Name, Online: row.Online != 0, StartedBy: row.StartedBy}
		if n := agent(row.ID); n != nil && lead.ID != "" {
			n.LeadSession = &lead
		}
	}
	startedBy, err := dborg.OnlineSessionStarters(s.db)
	if err != nil {
		return err
	}
	for _, n := range byRef {
		for i := range n.Sessions {
			n.Sessions[i].StartedBy = startedBy[n.Sessions[i].ID]
		}
	}
	scopes, err := s.AllScopes()
	if err != nil {
		return err
	}
	for _, sc := range scopes {
		if n := agent(sc.Node); n != nil {
			n.Scopes = append(n.Scopes, sc)
		}
	}
	return nil
}

// GraphForRoot is GraphForRef limited, when root is set, to one subtree of
// the org tree: the Agent root and every Agent under it, with the edges
// between them. root OrgRoot keeps every Agent the tree places under the
// owner.
func (s *Store) GraphForRoot(ref *protocol.GraphRef, root string) (protocol.Graph, error) {
	g, err := s.GraphForRef(ref)
	if err != nil || root == "" {
		return g, err
	}
	children := map[string][]string{}
	found := root == protocol.OrgRoot
	for _, n := range g.Nodes {
		if n.Ref == nil || n.Ref.Kind != "agent" {
			continue
		}
		found = found || n.Ref.ID == root
		if n.ReportsTo != "" {
			children[n.ReportsTo] = append(children[n.ReportsTo], n.Ref.ID)
		}
	}
	if !found {
		return protocol.Graph{}, reject("unknown agent %q in root", root)
	}
	keep := map[string]bool{}
	for queue := []string{root}; len(queue) > 0; queue = queue[1:] {
		if !keep[queue[0]] {
			keep[queue[0]] = true
			queue = append(queue, children[queue[0]]...)
		}
	}
	kept := func(r *protocol.GraphRef) bool { return r != nil && r.Kind == "agent" && keep[r.ID] }
	out := protocol.Graph{Warnings: g.Warnings, Nodes: []protocol.Node{}, Edges: []protocol.Edge{}}
	for _, n := range g.Nodes {
		if kept(n.Ref) {
			out.Nodes = append(out.Nodes, n)
		}
	}
	for _, e := range g.Edges {
		if kept(e.FromRef) && kept(e.ToRef) {
			out.Edges = append(out.Edges, e)
		}
	}
	return out, nil
}

// sessionOrgLines are the two org lines of agent_sessions_find. The session
// reports to its parent in the Sessions tree (decision 0193), named by that
// session's Agent; a root names its Agent's parent in the org tree.
// Every scope another Agent holds over the session's Agent, Repo, or all, is someone it also answers to.
func (s *Store) SessionOrgLines(a protocol.AgentView) (reportsTo, also string, err error) {
	agent, repo := a.AgentID, a.RepoContext
	switch {
	case a.NoParent != "":
		reportsTo = "no parent: " + a.NoParent
	case a.Parent != "":
		who, name, err := dborg.SessionAgentAndName(s.db, a.Parent)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", "", err
		}
		name = FirstNonEmpty(name, a.Parent)
		reportsTo = name
		if who != "" && a.Worker == nil {
			reportsTo = who + " (lead session " + name + ")"
		}
	default:
		reportsTo = a.ReportsTo
	}
	scopes, err := dborg.ScopesOver(s.db, agent, repo)
	if err != nil {
		return "", "", err
	}
	var holders []string
	kinds := map[string][]string{}
	for _, s := range scopes {
		if kinds[s.Node] == nil {
			holders = append(holders, s.Node)
		}
		kinds[s.Node] = append(kinds[s.Node], s.Kind)
	}
	parts := make([]string, 0, len(holders))
	for _, node := range holders {
		parts = append(parts, node+" ("+strings.Join(kinds[node], ", ")+")")
	}
	return reportsTo, strings.Join(parts, ", "), nil
}

// Why a session was stood down. The value is stored in sessions.stood_down.
const (
	StoodDownStopped = "stopped"
	StoodDownMerger  = "merger"
	StoodDownLead    = "lead"
)

// StandDownTx marks a session stood down for why, with the session that took
// over its work, or none. A session that is stood down already keeps its
// first reason and successor: the first step down is the one that named who
// took over. The mark is cleared when the session comes online again
// (upsertSession), since only the owner or the CTO starts a stopped session.
func StandDownTx(q Execer, session, why, successor string) error {
	if session == "" || session == successor {
		return nil
	}
	return dborg.StandDown(q, session, why, successor)
}

// ClearStoodDownTx ends the mark of a session the owner or the CTO gives a
// role again: his newest word is that it works.
func ClearStoodDownTx(q Execer, session string) error {
	if session == "" {
		return nil
	}
	return dborg.ClearStoodDown(q, session)
}
