package gateway

import (
	"database/sql"
	"errors"
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

// The Sessions tree is computed by one rule (decision 0205). sessionParent is
// the only code that places a session, and a session's parent is its lead:
// the session view carries it as Parent, sessionLeadQ returns it, and the TUI,
// routing, the CTO send gate and the place text all read it.

// placeGraph is what the rule reads.
type placeGraph struct {
	// lead is the live lead session of each Agent (agents.lead_session, not
	// archived and not replaced). An Agent that leads a Repo and has no live
	// session at all has its drawn lead here (rule 5).
	lead map[string]string
	// leads holds the Agents that lead a live Repo.
	leads map[string]bool
	// repoLead is the lead Agent of each live Repo.
	repoLead map[string]string
	// cto and chief are the CTO session and the chief of staff session.
	cto, chief string
	// callers holds the sessions that started the workers being placed, so a
	// worker's place can follow its caller's level (rule 1).
	callers map[string]placeSession
}

// placeSession is the part of a session the rule reads.
type placeSession struct {
	id, agent, repo string
	// worker is the session that started this one, for a worker.
	worker string
	// root is set for the owner, the CTO and bots: they sit at the top.
	root bool
}

// sessionParent places one session (decision 0205), by the session's own
// Repo, never by the other Repos its Agent works in:
//
//  1. A worker sits under the session that started it, unless that session
//     is a member (rule 4 places it): then it sits under the member's lead
//     session, so workers stay at the bottom, never a fourth level. The
//     member stays the worker's caller; only the tree position changes.
//  2. The owner, the CTO, bots and the chief of staff sit at the top.
//  3. The lead session of an Agent that leads a Repo sits under the CTO.
//  4. Any other session of a Repo sits under the lead session of the Repo's
//     lead Agent.
//  5. A session in no Repo, or in a Repo with no lead session, sits under the
//     CTO.
//
// An Agent that leads a Repo and has no live session at all is drawn with its
// most recently active session as its lead (loadDrawnLeads). Without a CTO
// session the CTO's place is the top. noParent stays empty: every session has
// a place.
func sessionParent(s placeSession, g placeGraph) (parent, noParent string) {
	switch {
	case s.worker != "":
		// A worker that started a worker stays under its caller: only a
		// member's worker moves up.
		if c, ok := g.callers[s.worker]; ok && c.worker == "" {
			if lead := memberLead(c, g); lead != "" {
				return lead, ""
			}
		}
		return s.worker, ""
	case s.root || s.id == g.cto || s.id == g.chief:
		return "", ""
	case s.agent != "" && g.leads[s.agent] && g.lead[s.agent] == s.id:
		return g.cto, ""
	}
	if lead := memberLead(s, g); lead != "" {
		return lead, ""
	}
	return g.cto, ""
}

// memberLead is the lead session of a member (rule 4): the live lead session
// of its Repo's lead Agent. It is empty for any session rules 2, 3 and 5 place.
func memberLead(s placeSession, g placeGraph) string {
	if s.root || s.id == g.cto || s.id == g.chief || (s.agent != "" && g.leads[s.agent] && g.lead[s.agent] == s.id) {
		return ""
	}
	if lead := g.lead[g.repoLead[s.repo]]; lead != s.id {
		return lead
	}
	return ""
}

// loadPlaceGraph reads what sessionParent needs.
func loadPlaceGraph(q leadDB) (placeGraph, error) {
	g := placeGraph{lead: map[string]string{}, leads: map[string]bool{}, repoLead: map[string]string{}}
	rows, err := q.Query(`SELECT a.id, a.lead_session FROM agents a JOIN sessions s ON s.id=a.lead_session
		WHERE a.tombstone=0 AND s.archived_at=0 AND s.replaced_by=''`)
	if err != nil {
		return g, err
	}
	for rows.Next() {
		var agent, session string
		if err := rows.Scan(&agent, &session); err != nil {
			rows.Close()
			return g, err
		}
		g.lead[agent] = session
	}
	if err := rows.Close(); err != nil {
		return g, err
	}
	rows, err = q.Query(`SELECT r.id, COALESCE(r.lead_agent_id,'') FROM repos r WHERE r.archived=0`)
	if err != nil {
		return g, err
	}
	for rows.Next() {
		var repo, agent string
		if err := rows.Scan(&repo, &agent); err != nil {
			rows.Close()
			return g, err
		}
		if agent != "" {
			g.repoLead[repo], g.leads[agent] = agent, true
		}
	}
	if err := rows.Close(); err != nil {
		return g, err
	}
	if err := loadDrawnLeads(q, g); err != nil {
		return g, err
	}
	err = q.QueryRow(`SELECT COALESCE((SELECT s.id FROM gateway_state st JOIN sessions s ON s.id=st.value
		WHERE st.key='cto_session' AND s.archived_at=0 AND s.replaced_by=''),''),
		COALESCE((SELECT value FROM gateway_state WHERE key=?),'')`, chiefSessionKey).Scan(&g.cto, &g.chief)
	if err != nil {
		return g, err
	}
	return g, nil
}

// loadDrawnLeads applies rule 5 for drawing only: an Agent that leads
// something, has no live lead session and no online session at all, gets its
// most recently active session as its lead in g.lead. Nothing is pinned, so
// I1 pins a real lead once one of its sessions is live again. Without this,
// a project whose sessions are all offline would draw as several roots or
// "no lead" markers.
func loadDrawnLeads(q leadDB, g placeGraph) error {
	var missing []string
	for agent := range g.leads {
		if g.lead[agent] == "" {
			missing = append(missing, agent)
		}
	}
	// A tree where every leading Agent has its lead session costs no query.
	if len(missing) == 0 {
		return nil
	}
	live := map[string]bool{}
	rows, err := q.Query(`SELECT DISTINCT agent_id FROM sessions WHERE online=1 AND archived_at=0 AND replaced_by='' AND agent_id<>''`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var agent string
		if err := rows.Scan(&agent); err != nil {
			rows.Close()
			return err
		}
		live[agent] = true
	}
	if err := rows.Close(); err != nil {
		return err
	}
	var args []any
	for _, agent := range missing {
		if !live[agent] {
			args = append(args, agent)
		}
	}
	if len(args) == 0 {
		return nil
	}
	rows, err = q.Query(`SELECT s.agent_id, s.id FROM sessions s WHERE s.agent_id IN (?`+strings.Repeat(",?", len(args)-1)+`)
		AND `+leadCandidateOfSQL("s.agent_id")+`
		ORDER BY MAX(s.last_active, s.last_seen) DESC, s.id`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var agent, session string
		if err := rows.Scan(&agent, &session); err != nil {
			return err
		}
		if g.lead[agent] == "" {
			g.lead[agent] = session
		}
	}
	return rows.Err()
}

// placeOf is what the rule reads from a session row.
func placeOf(a protocol.AgentView) placeSession {
	s := placeSession{id: a.SessionID, agent: a.AgentID, repo: a.RepoContext,
		root: protocol.IsOwner(a.Harness) || a.Harness == "cto" || a.Harness == "bot"}
	if a.Worker != nil {
		s.worker = a.Worker.Owner
	}
	return s
}

// loadCallers reads the sessions that started the workers in rows. It costs
// no query when no row is a worker.
func loadCallers(q leadDB, rows []protocol.AgentView, g *placeGraph) error {
	var ids []any
	seen := map[string]bool{}
	for _, a := range rows {
		if a.Worker != nil && a.Worker.Owner != "" && !seen[a.Worker.Owner] {
			seen[a.Worker.Owner] = true
			ids = append(ids, a.Worker.Owner)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	r, err := q.Query(`SELECT id,COALESCE(agent_id,''),COALESCE(repo_id,''),harness,
		COALESCE(CASE WHEN json_valid(worker) THEN json_extract(worker,'$.owner') END,'')
		FROM sessions WHERE id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, ids...)
	if err != nil {
		return err
	}
	defer r.Close()
	g.callers = map[string]placeSession{}
	for r.Next() {
		var c placeSession
		var harness string
		if err := r.Scan(&c.id, &c.agent, &c.repo, &harness, &c.worker); err != nil {
			return err
		}
		c.root = protocol.IsOwner(harness) || harness == "cto" || harness == "bot"
		g.callers[c.id] = c
	}
	return r.Err()
}

// fillPlacement gives each row its place in the Sessions tree (Parent) and
// the parent the org tree computes for its Agent (ReportsTo). The one-row
// read and the list both use it, so a row says the same either way.
func fillPlacement(q leadDB, rows []protocol.AgentView) error {
	if len(rows) == 0 {
		return nil
	}
	parents, err := agentParentsQ(q)
	if err != nil {
		return err
	}
	g, err := loadPlaceGraph(q)
	if err != nil {
		return err
	}
	if err := loadCallers(q, rows, &g); err != nil {
		return err
	}
	for i := range rows {
		if rows[i].AgentID != "" {
			rows[i].ReportsTo = parents[rows[i].AgentID]
		}
		rows[i].Parent, rows[i].NoParent = sessionParent(placeOf(rows[i]), g)
	}
	return nil
}

// sessionLeadInfo is one session as the placement rule reads it, what the
// readers of its lead also ask about it, and that lead.
type sessionLeadInfo struct {
	placeSession
	// name is what the session goes by in text.
	name, harness string
	// isWorker is set for a session with a worker record; worker is its caller.
	// merger is set for a session that runs as a merger Agent.
	isWorker, merger bool
	// repoName and repoLeadAgent are of the session's Repo. An archived Repo
	// has no lead Agent.
	repoName, repoLeadAgent string
	repoArchived            bool
	// cto and chief are the stored CTO and chief of staff sessions.
	cto, chief string
	// lead is the session's parent in the Sessions tree (decision 0205). It is
	// empty for a session at the top or one the tree does not hold.
	lead string

	online, archived, replaced, noNode, ctoGone bool
	// pin and repoPin are the live lead sessions of agent and repoLeadAgent.
	pin, repoPin string
}

// sessionLeadRowSQL reads one session and both lead pins the rule may need, by
// primary key only.
const sessionLeadRowSQL = `SELECT COALESCE(s.agent_id,''), COALESCE(s.repo_id,''), s.harness, COALESCE(NULLIF(s.name,''),s.id),
	s.worker<>'', COALESCE(CASE WHEN json_valid(s.worker) THEN json_extract(s.worker,'$.owner') END,''),
	s.online<>0, s.archived_at<>0, s.replaced_by<>'', n.id IS NULL, COALESCE(a.role,'')='merger',
	COALESCE(NULLIF(r.display_name,''),s.repo_id,''), COALESCE(CASE WHEN r.archived=0 THEN r.lead_agent_id END,''), COALESCE(r.archived,0)<>0,
	COALESCE(ct.value,''), c.id IS NULL, COALESCE(ch.value,''), COALESCE(p.id,''), COALESCE(rp.id,'')
	FROM sessions s
	LEFT JOIN nodes n ON n.id=s.node_id
	LEFT JOIN agents a ON a.id=s.agent_id
	LEFT JOIN sessions p ON p.id=a.lead_session AND a.tombstone=0 AND p.archived_at=0 AND p.replaced_by=''
	LEFT JOIN repos r ON r.id=s.repo_id
	LEFT JOIN agents ra ON ra.id=r.lead_agent_id AND r.archived=0 AND ra.tombstone=0
	LEFT JOIN sessions rp ON rp.id=ra.lead_session AND rp.archived_at=0 AND rp.replaced_by=''
	LEFT JOIN gateway_state ct ON ct.key='cto_session'
	LEFT JOIN sessions c ON c.id=ct.value AND c.archived_at=0 AND c.replaced_by=''
	LEFT JOIN gateway_state ch ON ch.key=?
	WHERE s.id=?`

func sessionLeadRowQ(q leadDB, session string) (i sessionLeadInfo, ok bool, err error) {
	err = q.QueryRow(sessionLeadRowSQL, chiefSessionKey, session).Scan(&i.agent, &i.repo, &i.harness, &i.name,
		&i.isWorker, &i.worker, &i.online, &i.archived, &i.replaced, &i.noNode, &i.merger,
		&i.repoName, &i.repoLeadAgent, &i.repoArchived, &i.cto, &i.ctoGone, &i.chief, &i.pin, &i.repoPin)
	if errors.Is(err, sql.ErrNoRows) {
		return sessionLeadInfo{}, false, nil
	}
	if err != nil {
		return sessionLeadInfo{}, false, err
	}
	i.id = session
	i.root = protocol.IsOwner(i.harness) || i.harness == "cto" || i.harness == "bot"
	return i, true, nil
}

// sessionLeadInfoQ places one session with sessionParent, on a graph that
// holds only what the rule reads for it, so no reader loads the tree. ok is
// false for a session that does not exist. An archived session, and one with no
// machine, is not in the tree and has no lead.
func sessionLeadInfoQ(q leadDB, session string) (sessionLeadInfo, bool, error) {
	i, ok, err := sessionLeadRowQ(q, session)
	if err != nil || !ok || i.archived || (i.noNode && i.harness != "bot") {
		return i, ok, err
	}
	g := placeGraph{lead: map[string]string{}, leads: map[string]bool{}, repoLead: map[string]string{}, chief: i.chief}
	if !i.ctoGone {
		g.cto = i.cto
	}
	switch {
	case i.worker != "":
		var c sessionLeadInfo
		var found bool
		if c, found, err = sessionLeadRowQ(q, i.worker); found && c.worker == "" {
			g.callers = map[string]placeSession{c.id: c.placeSession}
			err = addLeads(q, g, c)
		}
	case !i.root && i.id != g.cto && i.id != g.chief:
		err = addLeads(q, g, i)
	}
	if err != nil {
		return i, true, err
	}
	i.lead, _ = sessionParent(i.placeSession, g)
	return i, true, nil
}

// addLeads puts into g the lead sessions that decide the place of s: the one of
// its Repo's lead Agent (rule 4), and its own Agent's when that is s (rule 3).
func addLeads(q leadDB, g placeGraph, s sessionLeadInfo) (err error) {
	if agent := s.repoLeadAgent; agent != "" {
		lead := s.repoPin
		if lead == "" {
			if lead, err = drawnLeadQ(q, agent); err != nil {
				return err
			}
		}
		g.repoLead[s.repo], g.leads[agent], g.lead[agent] = agent, true, lead
	}
	if s.agent == "" || s.agent == s.repoLeadAgent {
		return nil
	}
	// Only the pinned session can lead, or with no pin the drawn one, and an
	// online session means its Agent draws none.
	lead := s.pin
	if lead != s.id && (lead != "" || s.online && !s.archived && !s.replaced) {
		return nil
	}
	// Ask this before drawnLeadQ: it reads the Repos, not every session.
	leads, err := agentLeadsAnythingQ(q, s.agent)
	if err != nil || !leads {
		return err
	}
	if lead == "" {
		lead, err = drawnLeadQ(q, s.agent)
	}
	g.leads[s.agent], g.lead[s.agent] = true, lead
	return err
}

// drawnLeadSQL is loadDrawnLeads for one Agent with no lead pin.
var drawnLeadSQL = `SELECT s.id FROM sessions s WHERE ` + leadCandidateSQL + `
	AND NOT EXISTS(SELECT 1 FROM sessions o WHERE o.agent_id=s.agent_id AND o.online=1 AND o.archived_at=0 AND o.replaced_by='')
	ORDER BY MAX(s.last_active, s.last_seen) DESC, s.id LIMIT 1`

func drawnLeadQ(q leadDB, agent string) (string, error) {
	return orgValue(q, drawnLeadSQL, agent)
}

// sessionLeadQ is the lead of one session (decision 0205): its parent in the
// Sessions tree, so what the owner sees is what every other part reads.
func sessionLeadQ(q leadDB, session string) (string, error) {
	i, _, err := sessionLeadInfoQ(q, session)
	return i.lead, err
}
