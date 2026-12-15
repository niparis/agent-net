package org

import (
	"database/sql"
	"errors"
	"strings"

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
	type agentRow struct{ id, role string }
	rows, err := q.Query(`SELECT id, role FROM agents WHERE tombstone=0 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	var agents []agentRow
	for rows.Next() {
		var a agentRow
		if err = rows.Scan(&a.id, &a.role); err != nil {
			rows.Close()
			return nil, err
		}
		agents = append(agents, a)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	repoLead := map[string]string{}
	leadsRepo := map[string]bool{}
	rows, err = q.Query(`SELECT id, COALESCE(lead_agent_id,''), archived FROM repos ORDER BY id`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, lead string
		var archived int
		if err = rows.Scan(&id, &lead, &archived); err != nil {
			rows.Close()
			return nil, err
		}
		repoLead[id] = lead
		if lead != "" && archived == 0 {
			leadsRepo[lead] = true
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	mergerRepo, err := OrgPairs(q, `SELECT s.agent_id, MIN(r.id) FROM repos r JOIN sessions s ON s.id=r.merger_session WHERE s.agent_id IS NOT NULL GROUP BY s.agent_id`)
	if err != nil {
		return nil, err
	}
	scoped, err := OrgPairs(q, `SELECT node, MIN(SUBSTR(over_ref,6)) FROM node_scopes WHERE kind='merge' AND over_ref LIKE 'repo:%' GROUP BY node`)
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
	rows, err = q.Query(`SELECT s.agent_id, s.repo_id FROM sessions s
		WHERE s.worker='' AND s.archived_at=0 AND s.agent_id IS NOT NULL AND s.agent_id<>'' AND s.repo_id IS NOT NULL AND s.repo_id<>''
		ORDER BY s.online DESC, s.last_active DESC, s.id`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var agent, repo string
		if err = rows.Scan(&agent, &repo); err != nil {
			rows.Close()
			return nil, err
		}
		if decided[agent] {
			continue
		}
		decided[agent] = true
		if lead := repoLead[repo]; lead != "" && lead != agent && leadsRepo[lead] {
			workLead[agent] = lead
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	parents := make(map[string]string, len(agents))
	for _, a := range agents {
		switch {
		case a.id == "cto":
			parents[a.id] = protocol.OrgRoot
		case a.role == "merger":
			repo := mergerRepo[a.id]
			if repo == "" && strings.HasSuffix(a.id, "-merger") {
				repo = strings.TrimSuffix(a.id, "-merger")
			}
			if lead := repoLead[repo]; lead != "" && lead != a.id {
				parents[a.id] = lead
			}
		case leadsRepo[a.id]:
			parents[a.id] = "cto"
		case workLead[a.id] != "":
			parents[a.id] = workLead[a.id]
		default:
			parents[a.id] = "cto"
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
	if _, err := tx.Exec(`INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES(?,?,'merger',?,?,0)
		ON CONFLICT(id) DO UPDATE SET role='merger',tombstone=0,updated_at=excluded.updated_at`, agent, project+" merger", now, now); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE sessions SET agent_id=? WHERE id=?`, agent, session)
	return err
}

// setAgentLeadSessionTx makes session the lead session of agent. The session
// that led before is stood down, so its messages go to the new lead. Its
// workers keep it as their caller: the daemon that runs them holds the caller
// and reports it on every sync, so only a replace, which tells that daemon,
// moves them.
func (s *Store) SetAgentLeadSessionTx(q ReadWriter, agent, session string) error {
	var previous string
	if err := q.QueryRow(`SELECT COALESCE(lead_session,'') FROM agents WHERE id=?`, agent).Scan(&previous); err != nil && err != sql.ErrNoRows {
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
	_, err := q.Exec(`UPDATE agents SET lead_session=? WHERE id=?`, session, agent)
	return err
}

// StoredEdge reads an edge back as stored, with typed endpoints.
func (s *Store) StoredEdge(e protocol.Edge) (protocol.Edge, error) {
	e = LegacyRefEdge(e)
	if err := s.db.QueryRow(`SELECT mode,rule FROM graph_edges WHERE source=? AND target=? AND kind=?`, e.From, e.To, e.Kind).Scan(&e.Mode, &e.Rule); err != nil {
		return e, err
	}
	TypedHistoryEdge(&e)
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
		err = s.db.QueryRow(`SELECT `+repoTopAgentExpr+`,
			(SELECT a.lead_session FROM agents a WHERE a.id=`+repoTopAgentExpr+`) FROM repos WHERE id=?`, ref.ID).Scan(&agent, &session)
	default:
		err = s.db.QueryRow(`SELECT id,lead_session FROM agents WHERE id=?`, ref.ID).Scan(&agent, &session)
	}
	out.Agent, out.LeadSession = agent.String, session.String
	return out, err
}

// OrgSessionNameSQL names session x the way the graph lists a session: its
// name, else its harness title.
const OrgSessionNameSQL = `COALESCE(NULLIF(x.name,''),x.title,'')`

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
	rows, err := s.db.Query(`SELECT a.id, a.lead_session, ` + OrgSessionNameSQL + `, COALESCE(x.online,0), COALESCE(x.started_by,'')
		FROM agents a
		LEFT JOIN sessions x ON x.id=a.lead_session
		WHERE a.tombstone=0 AND a.lead_session IS NOT NULL`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		var lead protocol.GraphSession
		if err = rows.Scan(&id, &lead.ID, &lead.Name, &lead.Online, &lead.StartedBy); err != nil {
			rows.Close()
			return err
		}
		if n := agent(id); n != nil && lead.ID != "" {
			n.LeadSession = &lead
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	rows, err = s.db.Query(`SELECT id, started_by FROM sessions WHERE online=1 AND agent_id IS NOT NULL`)
	if err != nil {
		return err
	}
	startedBy := map[string]string{}
	for rows.Next() {
		var id, by string
		if err = rows.Scan(&id, &by); err != nil {
			rows.Close()
			return err
		}
		startedBy[id] = by
	}
	err = rows.Err()
	rows.Close()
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
		var who, name string
		err = s.db.QueryRow(`SELECT COALESCE(x.agent_id,''), `+OrgSessionNameSQL+` FROM sessions x WHERE x.id=?`, a.Parent).Scan(&who, &name)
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
	rows, err := s.db.Query(`SELECT ns.node, ns.kind FROM node_scopes ns WHERE ns.node<>?1 AND (ns.over_ref='all'
		OR ns.over_ref='agent:'||?1 OR ns.over_ref='repo:'||?2)
		ORDER BY ns.node, ns.kind`, agent, repo)
	if err != nil {
		return "", "", err
	}
	defer rows.Close()
	var holders []string
	kinds := map[string][]string{}
	for rows.Next() {
		var node, kind string
		if err := rows.Scan(&node, &kind); err != nil {
			return "", "", err
		}
		if kinds[node] == nil {
			holders = append(holders, node)
		}
		kinds[node] = append(kinds[node], kind)
	}
	parts := make([]string, 0, len(holders))
	for _, node := range holders {
		parts = append(parts, node+" ("+strings.Join(kinds[node], ", ")+")")
	}
	return reportsTo, strings.Join(parts, ", "), rows.Err()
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
	_, err := q.Exec(`UPDATE sessions SET stood_down=?, stood_down_for=? WHERE id=? AND stood_down='' AND worker=''`, why, successor, session)
	return err
}

// ClearStoodDownTx ends the mark of a session the owner or the CTO gives a
// role again: his newest word is that it works.
func ClearStoodDownTx(q Execer, session string) error {
	if session == "" {
		return nil
	}
	_, err := q.Exec(`UPDATE sessions SET stood_down='', stood_down_for='' WHERE id=? AND stood_down<>''`, session)
	return err
}
