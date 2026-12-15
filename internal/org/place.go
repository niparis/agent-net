package org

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

const PlacePrefix = "[agent-net] "

func namesLine(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// memberLead names the lead a session answers to inside its Repo, or "" when
// it has none (decision 0205): a Repo's lead, a merger, the owner, the CTO, a
// worker, and a session whose lead session is archived or replaced (nothing
// leads then, so nobody is told to hand work to it).
func (s *Store) MemberLead(session string) (lead, repoName string, err error) {
	i, _, err := SessionLeadInfoQ(s.db, session)
	if err != nil {
		return "", "", err
	}
	lead = s.memberLeadLabel(i, session)
	if lead == "" {
		return "", "", nil
	}
	return lead, i.RepoName, nil
}

func (s *Store) memberLeadLabel(i SessionLeadInfo, session string) string {
	if i.Repo == "" || i.IsWorker || protocol.IsOwner(i.Harness) || i.Harness == "cto" || i.Merger || i.Lead == "" || i.Lead == i.CTO || i.Lead == session {
		return ""
	}
	return SessionLabel(s.db, i.Lead)
}

// placeText is the "your place" block for one session. It is empty for the
// owner, the CTO and a session the tree puts at the top.
func (s *Store) PlaceText(session string) (string, error) {
	i, ok, err := SessionLeadInfoQ(s.db, session)
	if err != nil || !ok || protocol.IsOwner(i.Harness) || i.Harness == "cto" || session == i.CTO {
		return "", err
	}
	if i.Worker != "" {
		return PlacePrefix + "Your caller: " + SessionLabel(s.db, i.Worker) + ". Report to it, not to the owner.", nil
	}
	lead, agent := i.Lead, i.Agent
	var lines []string
	// A Repo's lead session sits under the CTO session, or has no parent
	// while no CTO session is registered (decision 0205).
	if lead == i.CTO || lead == "" {
		// Only the pinned lead session leads its Agent's Repos. Another
		// session under the CTO (in no Repo, or in a Repo with no lead
		// session) is told its lead only.
		var ledRepos []RepoRef
		pinned, err := IsLeadSessionQ(s.db, agent, session)
		if err != nil {
			return "", err
		}
		if pinned {
			if ledRepos, err = LedReposQ(s.db, agent); err != nil {
				return "", err
			}
		}
		if lead == "" && len(ledRepos) == 0 {
			return "", nil
		}
		for _, r := range ledRepos {
			names, err := s.RepoMemberNames(r.ID, agent)
			if err != nil {
				return "", err
			}
			line := "You lead repo " + r.Name + "."
			if len(names) > 0 {
				line += " Members: " + namesLine(names) + "."
			}
			lines = append(lines, line)
		}
		lines = append(lines, "Your lead: the CTO. Owner questions go to the CTO.")
	} else {
		// The member's merge line is the charter's steps line
		// (NodeContextForMember), so it is not repeated here.
		name := SessionLabel(s.db, lead)
		lines = append(lines, "Your lead: "+name+". Owner questions go to "+name+".")
	}
	return PlacePrefix + strings.Join(lines, " "), nil
}

// repoMemberNames lists the other agents that have sessions in a repo. A
// merger has its own Agent but is not crew the lead answers for (decision 0160).
func (s *Store) RepoMemberNames(repo, ownAgent string) ([]string, error) {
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
func (s *Store) ContextText(session string) (string, error) {
	place, err := s.PlaceText(session)
	if err != nil {
		return "", err
	}
	// A worker's brief holds its charter. Its turns carry only its caller.
	if worker, err := s.IsWorkerSession(session); err != nil || worker {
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
		graph = WithAgentCharter(graph, c.Project, c.AgentCharter)
	}
	i, _, err := SessionLeadInfoQ(s.db, session)
	if err != nil {
		return "", err
	}
	lead := s.memberLeadLabel(i, session)
	text := protocol.NodeContextForMember(graph, c.Project, c.Settings, lead)
	// A session with a repo node reads its Agent's charter in the node's charter
	// line (WithAgentCharter). A session with no node, the CTO, reads its Agent's
	// charter as text here, as policy.get gives it.
	if c.Repo == "" {
		text = c.AgentText
	}
	// A node's effective charter already joins the global rules and refuses. A
	// session no node covers gets the global level alone.
	if text, err = s.WithGlobalLevel(text); err != nil {
		return "", err
	}
	if i.Merger {
		text = strings.TrimSpace(text + "\n\n" + protocol.MergerBrief)
	}
	if text != "" && place != "" {
		return place + "\n" + text, nil
	}
	return place + text, nil
}

// WithAgentCharter gives the session's node the charter its Agent resolves
// to. The Agent's charter is the whole chain (global, repo, agent), so it
// holds the node's own values and the Agent's on top: the session reads one
// charter line, not the node's and then the Agent's again.
func WithAgentCharter(g protocol.Graph, project string, agent protocol.Charter) protocol.Graph {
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

// withNewSessionCharter is WithAgentCharter for a session that is not
// registered yet: agent is the one chosen at the start, or else the one the
// gateway will give it.
func (s *Store) WithNewSessionCharter(g protocol.Graph, project, agent string) (protocol.Graph, error) {
	repo := ChartedProject(g, project)
	if repo == "" {
		return g, nil
	}
	var err error
	if agent == "" {
		if agent, err = s.NewSessionAgent(repo); err != nil || agent == "" {
			return g, err
		}
	}
	c, err := s.EffectiveCharter(repo, agent)
	if err != nil {
		return g, err
	}
	return WithAgentCharter(g, project, c), nil
}

// SessionLabel is the name a session goes by in text, or its ID.
func SessionLabel(q interface{ QueryRow(string, ...any) *sql.Row }, id string) string {
	var name string
	if q.QueryRow(`SELECT COALESCE(NULLIF(s.name,''),s.id) FROM sessions s WHERE s.id=?`, id).Scan(&name) != nil || name == "" {
		return id
	}
	return name
}

// isWorkerSession says whether a session is an agent-net worker.
func (s *Store) IsWorkerSession(session string) (bool, error) {
	var worker bool
	err := s.db.QueryRow(`SELECT worker<>'' FROM sessions WHERE id=?`, session).Scan(&worker)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return worker, err
}
