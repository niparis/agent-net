package org

import (
	"database/sql"
	"errors"

	dborg "github.com/niparis/agent-net/internal/db/org"
	"github.com/niparis/agent-net/internal/protocol"
)

// The Sessions tree is computed by one rule (decision 0205). SessionParent is
// the only code that places a session, and a session's parent is its lead:
// the session view carries it as Parent, SessionLeadQ returns it, and the TUI,
// routing, the CTO send gate and the place text all read it.

// PlaceGraph is what the rule reads.
type PlaceGraph struct {
	// lead is the live lead session of each Agent (agents.lead_session, not
	// archived and not replaced). An Agent that leads a Repo and has no live
	// session at all has its drawn lead here (rule 5).
	Lead map[string]string
	// leads holds the Agents that lead a live Repo.
	Leads map[string]bool
	// repoLead is the lead Agent of each live Repo.
	RepoLead map[string]string
	// cto is the CTO session.
	CTO string
	// callers holds the sessions that started the workers being placed, so a
	// worker's place can follow its caller's level (rule 1).
	Callers map[string]PlaceSession
}

// PlaceSession is the part of a session the rule reads.
type PlaceSession struct {
	ID, Agent, Repo string
	// worker is the session that started this one, for a worker.
	Worker string
	// root is set for the owner, the CTO and bots: they sit at the top.
	Root bool
}

// SessionParent places one session (decision 0205), by the session's own
// Repo, never by the other Repos its Agent works in:
//
//  1. A worker sits under the session that started it, unless that session
//     is a member (rule 4 places it): then it sits under the member's lead
//     session, so workers stay at the bottom, never a fourth level. The
//     member stays the worker's caller; only the tree position changes.
//  2. The owner, the CTO and bots sit at the top.
//  3. The lead session of an Agent that leads a Repo sits under the CTO.
//  4. Any other session of a Repo sits under the lead session of the Repo's
//     lead Agent.
//  5. A session in no Repo, or in a Repo with no lead session, sits under the
//     CTO.
//
// An Agent that leads a Repo and has no live session at all is drawn with its
// most recently active session as its lead (LoadDrawnLeads). Without a CTO
// session the CTO's place is the top. noParent stays empty: every session has
// a place.
func SessionParent(s PlaceSession, g PlaceGraph) (parent, noParent string) {
	switch {
	case s.Worker != "":
		// A worker that started a worker stays under its caller: only a
		// member's worker moves up.
		if c, ok := g.Callers[s.Worker]; ok && c.Worker == "" {
			if lead := memberLead(c, g); lead != "" {
				return lead, ""
			}
		}
		return s.Worker, ""
	case s.Root || s.ID == g.CTO:
		return "", ""
	case s.Agent != "" && g.Leads[s.Agent] && g.Lead[s.Agent] == s.ID:
		return g.CTO, ""
	}
	if lead := memberLead(s, g); lead != "" {
		return lead, ""
	}
	return g.CTO, ""
}

// memberLead is the lead session of a member (rule 4): the live lead session
// of its Repo's lead Agent. It is empty for any session rules 2, 3 and 5 place.
func memberLead(s PlaceSession, g PlaceGraph) string {
	if s.Root || s.ID == g.CTO || (s.Agent != "" && g.Leads[s.Agent] && g.Lead[s.Agent] == s.ID) {
		return ""
	}
	if lead := g.Lead[g.RepoLead[s.Repo]]; lead != s.ID {
		return lead
	}
	return ""
}

// LoadPlaceGraph reads what SessionParent needs.
func LoadPlaceGraph(q Querier) (PlaceGraph, error) {
	g := PlaceGraph{Lead: map[string]string{}, Leads: map[string]bool{}, RepoLead: map[string]string{}}
	pins, err := dborg.LeadPins(q)
	if err != nil {
		return g, err
	}
	for agent, session := range pins {
		g.Lead[agent] = session
	}
	leads, err := dborg.LiveRepoLeads(q)
	if err != nil {
		return g, err
	}
	for repo, agent := range leads {
		if agent != "" {
			g.RepoLead[repo], g.Leads[agent] = agent, true
		}
	}
	if err := LoadDrawnLeads(q, g); err != nil {
		return g, err
	}
	g.CTO, err = dborg.CTOSession(q)
	return g, err
}

// LoadDrawnLeads applies rule 5 for drawing only: an Agent that leads
// something, has no live lead session and no online session at all, gets its
// most recently active session as its lead in g.Lead. Nothing is pinned, so
// I1 pins a real lead once one of its sessions is live again. Without this,
// a project whose sessions are all offline would draw as several roots or
// "no lead" markers.
func LoadDrawnLeads(q Querier, g PlaceGraph) error {
	var missing []string
	for agent := range g.Leads {
		if g.Lead[agent] == "" {
			missing = append(missing, agent)
		}
	}
	// A tree where every leading Agent has its lead session costs no query.
	if len(missing) == 0 {
		return nil
	}
	live, err := dborg.OnlineAgentIDs(q)
	if err != nil {
		return err
	}
	var args []string
	for _, agent := range missing {
		if !live[agent] {
			args = append(args, agent)
		}
	}
	drawn, err := dborg.DrawnLeads(q, args)
	if err != nil {
		return err
	}
	for agent, session := range drawn {
		if g.Lead[agent] == "" {
			g.Lead[agent] = session
		}
	}
	return nil
}

// PlaceOf is what the rule reads from a session row.
func PlaceOf(a protocol.AgentView) PlaceSession {
	s := PlaceSession{ID: a.SessionID, Agent: a.AgentID, Repo: a.RepoContext,
		Root: protocol.IsOwner(a.Harness) || a.Harness == "cto" || a.Harness == "bot"}
	if a.Worker != nil {
		s.Worker = a.Worker.Owner
	}
	return s
}

// LoadCallers reads the sessions that started the workers in rows. It costs
// no query when no row is a worker.
func LoadCallers(q Querier, rows []protocol.AgentView, g *PlaceGraph) error {
	var ids []string
	seen := map[string]bool{}
	for _, a := range rows {
		if a.Worker != nil && a.Worker.Owner != "" && !seen[a.Worker.Owner] {
			seen[a.Worker.Owner] = true
			ids = append(ids, a.Worker.Owner)
		}
	}
	found, err := dborg.CallerSessions(q, ids)
	if err != nil {
		return err
	}
	g.Callers = map[string]PlaceSession{}
	for _, c := range found {
		place := PlaceSession{ID: c.ID, Agent: c.Agent, Repo: c.Repo, Worker: c.Worker,
			Root: protocol.IsOwner(c.Harness) || c.Harness == "cto" || c.Harness == "bot"}
		g.Callers[place.ID] = place
	}
	return nil
}

// FillPlacement gives each row its place in the Sessions tree (Parent) and
// the parent the org tree computes for its Agent (ReportsTo). The one-row
// read and the list both use it, so a row says the same either way.
func FillPlacement(q Querier, rows []protocol.AgentView) error {
	if len(rows) == 0 {
		return nil
	}
	parents, err := AgentParentsQ(q)
	if err != nil {
		return err
	}
	g, err := LoadPlaceGraph(q)
	if err != nil {
		return err
	}
	if err := LoadCallers(q, rows, &g); err != nil {
		return err
	}
	for i := range rows {
		if rows[i].AgentID != "" {
			rows[i].ReportsTo = parents[rows[i].AgentID]
		}
		rows[i].Parent, rows[i].NoParent = SessionParent(PlaceOf(rows[i]), g)
	}
	return nil
}

// SessionLeadInfo is one session as the placement rule reads it, what the
// readers of its lead also ask about it, and that lead.
type SessionLeadInfo struct {
	PlaceSession
	// name is what the session goes by in text.
	Name, Harness string
	// isWorker is set for a session with a worker record; worker is its caller.
	// merger is set for a session that runs as a merger Agent.
	IsWorker, Merger bool
	// repoName and repoLeadAgent are of the session's Repo. An archived Repo
	// has no lead Agent.
	RepoName, RepoLeadAgent string
	RepoArchived            bool
	// cto is the stored CTO session.
	CTO string
	// lead is the session's parent in the Sessions tree (decision 0205). It is
	// empty for a session at the top or one the tree does not hold.
	Lead string

	Online, Archived, Replaced, NoNode, CTOGone bool
	// pin and repoPin are the live lead sessions of agent and repoLeadAgent.
	Pin, RepoPin string
}

func sessionLeadRowQ(q Querier, session string) (i SessionLeadInfo, ok bool, err error) {
	row, err := dborg.PlaceRowOf(q, session)
	if errors.Is(err, sql.ErrNoRows) {
		return SessionLeadInfo{}, false, nil
	}
	if err != nil {
		return SessionLeadInfo{}, false, err
	}
	i.PlaceSession = PlaceSession{ID: session, Agent: row.Agent, Repo: row.Repo, Worker: row.Worker}
	i.Name, i.Harness = row.Name, row.Harness
	i.IsWorker, i.Merger = row.IsWorker, row.Merger
	i.RepoName, i.RepoLeadAgent, i.RepoArchived = row.RepoName, row.RepoLeadAgent, row.RepoArchived
	i.CTO, i.CTOGone = row.CTO, row.CTOGone
	i.Pin, i.RepoPin = row.Pin, row.RepoPin
	i.Online, i.Archived, i.Replaced, i.NoNode = row.Online, row.Archived, row.Replaced, row.NoNode
	i.Root = protocol.IsOwner(i.Harness) || i.Harness == "cto" || i.Harness == "bot"
	return i, true, nil
}

// SessionLeadInfoQ places one session with SessionParent, on a graph that
// holds only what the rule reads for it, so no reader loads the tree. ok is
// false for a session that does not exist. An archived session, and one with no
// machine, is not in the tree and has no lead.
func SessionLeadInfoQ(q Querier, session string) (SessionLeadInfo, bool, error) {
	i, ok, err := sessionLeadRowQ(q, session)
	if err != nil || !ok || i.Archived || (i.NoNode && i.Harness != "bot") {
		return i, ok, err
	}
	g := PlaceGraph{Lead: map[string]string{}, Leads: map[string]bool{}, RepoLead: map[string]string{}}
	if !i.CTOGone {
		g.CTO = i.CTO
	}
	switch {
	case i.Worker != "":
		var c SessionLeadInfo
		var found bool
		if c, found, err = sessionLeadRowQ(q, i.Worker); found && c.Worker == "" {
			g.Callers = map[string]PlaceSession{c.ID: c.PlaceSession}
			err = AddLeads(q, g, c)
		}
	case !i.Root && i.ID != g.CTO:
		err = AddLeads(q, g, i)
	}
	if err != nil {
		return i, true, err
	}
	i.Lead, _ = SessionParent(i.PlaceSession, g)
	return i, true, nil
}

// AddLeads puts into g the lead sessions that decide the place of s: the one of
// its Repo's lead Agent (rule 4), and its own Agent's when that is s (rule 3).
func AddLeads(q Querier, g PlaceGraph, s SessionLeadInfo) (err error) {
	if agent := s.RepoLeadAgent; agent != "" {
		lead := s.RepoPin
		if lead == "" {
			if lead, err = DrawnLeadQ(q, agent); err != nil {
				return err
			}
		}
		g.RepoLead[s.Repo], g.Leads[agent], g.Lead[agent] = agent, true, lead
	}
	if s.Agent == "" || s.Agent == s.RepoLeadAgent {
		return nil
	}
	// Only the pinned session can lead, or with no pin the drawn one, and an
	// online session means its Agent draws none.
	lead := s.Pin
	if lead != s.ID && (lead != "" || s.Online && !s.Archived && !s.Replaced) {
		return nil
	}
	// Ask this before DrawnLeadQ: it reads the Repos, not every session.
	leads, err := AgentLeadsAnythingQ(q, s.Agent)
	if err != nil || !leads {
		return err
	}
	if lead == "" {
		lead, err = DrawnLeadQ(q, s.Agent)
	}
	g.Leads[s.Agent], g.Lead[s.Agent] = true, lead
	return err
}

// DrawnLeadSQL is LoadDrawnLeads for one Agent with no lead pin.
var DrawnLeadSQL = dborg.DrawnLeadSQL

func DrawnLeadQ(q Querier, agent string) (string, error) {
	return dborg.DrawnLead(q, agent)
}

// SessionLeadQ is the lead of one session (decision 0205): its parent in the
// Sessions tree, so what the owner sees is what every other part reads.
func SessionLeadQ(q Querier, session string) (string, error) {
	i, _, err := SessionLeadInfoQ(q, session)
	return i.Lead, err
}
