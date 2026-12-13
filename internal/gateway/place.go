package gateway

import (
	"database/sql"
	"sort"
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

// Your place (decision 0205). Every session is told the one line it needs from
// the Sessions tree: who its lead is, where its owner questions go and, for a
// member, who merges. The text is one line, built from the live tree on every
// call, so it never goes stale.

const placePrefix = "[agent-net] "

func namesLine(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// memberLead names the lead a session answers to inside its Repo, or "" when
// it has none (decision 0205): a Repo's lead, a merger, the owner, the CTO, a
// worker, and a session whose lead session is archived or replaced (nothing
// leads then, so nobody is told to hand work to it). It reads the one lead
// answer, sessionLeadQ.
func (s *Store) memberLead(session string) (lead, repoName string, err error) {
	var repo, harness, worker, cto string
	err = s.db.QueryRow(`SELECT COALESCE(repo_id,''),harness,worker,COALESCE((SELECT value FROM gateway_state WHERE key='cto_session'),'') FROM sessions WHERE id=?`, session).Scan(&repo, &harness, &worker, &cto)
	if err == sql.ErrNoRows {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	if repo == "" || worker != "" || protocol.IsOwner(harness) || harness == "cto" {
		return "", "", nil
	}
	if merger, err := sessionIsMergerQ(s.db, session); err != nil || merger {
		return "", "", err
	}
	pin, err := sessionLeadQ(s.db, session)
	if err != nil || pin == "" || pin == cto || pin == session {
		return "", "", err
	}
	var gone bool
	if err = s.db.QueryRow(`SELECT archived_at<>0 OR replaced_by<>'' FROM sessions WHERE id=?`, pin).Scan(&gone); err == sql.ErrNoRows {
		return "", "", nil
	}
	if err != nil || gone {
		return "", "", err
	}
	if repoName, err = repoNameQ(s.db, repo); err != nil {
		return "", "", err
	}
	return sessionLabel(s.db, pin), repoName, nil
}

// placeText is the "your place" block for one session. It is empty for the
// owner, the CTO and a session the tree puts at the top.
func (s *Store) placeText(session string) (string, error) {
	var agent, repo, harness, worker, cto, chief string
	err := s.db.QueryRow(`SELECT COALESCE(agent_id,''),COALESCE(repo_id,''),harness,COALESCE(CASE WHEN json_valid(worker) THEN json_extract(worker,'$.owner') END,''),
		COALESCE((SELECT value FROM gateway_state WHERE key='cto_session'),''),
		COALESCE((SELECT value FROM gateway_state WHERE key=?),'')
		FROM sessions WHERE id=?`, chiefSessionKey, session).Scan(&agent, &repo, &harness, &worker, &cto, &chief)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if protocol.IsOwner(harness) || harness == "cto" || session == cto {
		return "", nil
	}
	if worker != "" {
		return placePrefix + "Your caller: " + sessionLabel(s.db, worker) + ". Report to it, not to the owner.", nil
	}
	if session == chief {
		return placePrefix + "You are the chief of staff. You report to the owner.", nil
	}
	lead, err := sessionLeadQ(s.db, session)
	if err != nil {
		return "", err
	}
	var lines []string
	// A Repo's lead session sits under the CTO session, or has no parent
	// while no CTO session is registered (decision 0205).
	if lead == cto || lead == "" {
		// Only the pinned lead session leads its Agent's Repos. Another
		// session under the CTO (in no Repo, or in a Repo with no lead
		// session) is told its lead only.
		var ledRepos []repoRef
		if isPinnedLeadQ(s.db, agent, session) {
			if ledRepos, err = ledReposQ(s.db, agent); err != nil {
				return "", err
			}
		}
		if lead == "" && len(ledRepos) == 0 {
			return "", nil
		}
		for _, r := range ledRepos {
			names, err := s.repoMemberNames(r.id, agent)
			if err != nil {
				return "", err
			}
			line := "You lead repo " + r.name + "."
			if len(names) > 0 {
				line += " Members: " + namesLine(names) + "."
			}
			lines = append(lines, line)
		}
		lines = append(lines, "Your lead: the CTO. Owner questions go to the chief of staff.")
	} else {
		// The member's merge line is the charter's steps line
		// (NodeContextForMember), so it is not repeated here.
		name := sessionLabel(s.db, lead)
		lines = append(lines, "Your lead: "+name+". Owner questions go to "+name+".")
	}
	return placePrefix + strings.Join(lines, " "), nil
}

// repoMemberNames lists the other agents that have sessions in a repo. A
// merger has its own Agent but is not crew the lead answers for (decision 0160).
func (s *Store) repoMemberNames(repo, ownAgent string) ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT a.display_name FROM sessions x JOIN agents a ON a.id=x.agent_id
		WHERE x.repo_id=? AND x.agent_id<>? AND a.role<>'merger' AND x.worker='' AND x.archived_at=0 AND x.harness NOT IN ('owner','cto')`, repo, ownAgent)
	if err != nil {
		return nil, err
	}
	return sortedNames(rows)
}

func sortedNames(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		if n != "" {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names, rows.Err()
}

// contextText is what context.get sends: the node charter, then the place.
func (s *Store) contextText(session string) (string, error) {
	place, err := s.placeText(session)
	if err != nil {
		return "", err
	}
	// A worker's brief holds its charter. Its turns carry only its caller.
	if worker, err := s.isWorkerSession(session); err != nil || worker {
		return place, err
	}
	c, err := s.resolveSessionContext(session)
	if err != nil {
		return "", err
	}
	graph, err := s.GraphFor(c.Project)
	if err != nil {
		return "", err
	}
	if c.Agent != "" {
		graph = withAgentCharter(graph, c.Project, c.AgentCharter)
	}
	lead, _, err := s.memberLead(session)
	if err != nil {
		return "", err
	}
	text := protocol.NodeContextForMember(graph, c.Project, c.Settings, lead)
	// A session with a repo node reads its Agent's charter in the node's charter
	// line (withAgentCharter). A session with no node, the CTO, reads its Agent's
	// charter as text here, as policy.get gives it.
	if c.Repo == "" {
		text = c.agentText()
	}
	// A node's effective charter already joins the global rules and refuses. A
	// session no node covers gets the global level alone.
	if text, err = s.withGlobalLevel(text); err != nil {
		return "", err
	}
	if text != "" && place != "" {
		return place + "\n" + text, nil
	}
	return place + text, nil
}

// withAgentCharter gives the session's node the charter its Agent resolves
// to. The Agent's charter is the whole chain (global, repo, agent), so it
// holds the node's own values and the Agent's on top: the session reads one
// charter line, not the node's and then the Agent's again.
func withAgentCharter(g protocol.Graph, project string, agent protocol.Charter) protocol.Graph {
	for i := range g.Nodes {
		if g.Nodes[i].Name != project {
			continue
		}
		c := &g.Nodes[i].Charter
		c.Purpose, c.Maturity, c.MaturityNote = agent.Purpose, agent.Maturity, agent.MaturityNote
		c.Rules, c.FeatureRequests, c.Accepts = agent.Rules, agent.FeatureRequests, agent.Accepts
		c.Refuses, c.Escalate, c.WorkMode = agent.Refuses, agent.Escalate, agent.WorkMode
		c.Sources = agent.Sources
	}
	return g
}

// sessionLabel is the name a session goes by in text, or its ID.
func sessionLabel(q interface{ QueryRow(string, ...any) *sql.Row }, id string) string {
	var name string
	if q.QueryRow(`SELECT COALESCE(NULLIF(s.name,''),s.id) FROM sessions s WHERE s.id=?`, id).Scan(&name) != nil || name == "" {
		return id
	}
	return name
}

// isPinnedLeadQ says whether session is the Agent's pinned lead session.
func isPinnedLeadQ(q leadDB, agent, session string) bool {
	var pinned string
	_ = q.QueryRow(`SELECT COALESCE(lead_session,'') FROM agents WHERE id=?`, agent).Scan(&pinned)
	return pinned == session
}

// isWorkerSession says whether a session is an agent-net worker.
func (s *Store) isWorkerSession(session string) (bool, error) {
	var worker bool
	err := s.db.QueryRow(`SELECT worker<>'' FROM sessions WHERE id=?`, session).Scan(&worker)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return worker, err
}
