package org

import (
	"database/sql"
	"encoding/json"
	"time"

	dborg "github.com/niparis/agent-net/internal/db/org"
)

// The org tree is how the gateway learns who reports to whom (decision 0160).

type MergerLeads map[string]string

// LoadMergerLeads uses the same tree as the session view, then checks all
// candidate parents together so the number of reads does not grow per merger.
func LoadMergerLeads(q Querier, caller string) (MergerLeads, error) {
	sessions, err := dborg.MergerLeadSessions(q, caller)
	if err != nil {
		return nil, err
	}
	return loadMergerLeads(q, sessions)
}

// LoadMergerLeadsForCallers resolves only the callers on a change-list page.
func LoadMergerLeadsForCallers(q Querier, callers []string) (MergerLeads, error) {
	if len(callers) == 0 {
		return MergerLeads{}, nil
	}
	raw, err := json.Marshal(callers)
	if err != nil {
		return nil, err
	}
	sessions, err := dborg.MergerLeadSessionsOfCallers(q, string(raw))
	if err != nil {
		return nil, err
	}
	return loadMergerLeads(q, sessions)
}

func loadMergerLeads(q Querier, sessions []dborg.MergerSession) (MergerLeads, error) {
	var mergers []PlaceSession
	for _, s := range sessions {
		mergers = append(mergers, PlaceSession{ID: s.ID, Agent: s.Agent, Repo: s.Repo})
	}
	parents := MergerLeads{}
	if len(mergers) == 0 {
		return parents, nil
	}
	// The rule of sessionLeadQ on one read of the tree, shared by all mergers.
	tree, err := LoadPlaceGraph(q)
	if err != nil {
		return nil, err
	}
	for _, merger := range mergers {
		parents[merger.ID], _ = SessionParent(merger, tree)
	}
	data, err := json.Marshal(parents)
	if err != nil {
		return nil, err
	}
	validated, err := dborg.ValidatedSessionParents(q, string(data))
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal([]byte(validated), &parents)
	return parents, err
}

// RepoSchema is the Repo layout of one store. A store from before the repo fold
// keeps a Repo's lead in repo_leads and its archive flag in archived_repos; one
// from before the org fold keeps owner_agent_id too. The shipped migration steps
// that place Agents or check scopes run on such a store, so they ask this which
// columns exist. Runtime readers use the columns directly.
type RepoSchema struct{ Folded, Mergers, Unified bool }

func RepoSchemaOf(q Querier) (RepoSchema, error) {
	hasLead, hasMerger, hasOwner, err := dborg.RepoColumns(q)
	return RepoSchema{Folded: hasLead, Mergers: hasMerger, Unified: hasLead && !hasOwner}, err
}

// lead is RepoTopAgentOfSQL for this store's layout.
func (r RepoSchema) Lead(repo string) string {
	if r.Unified {
		return RepoTopAgentOfSQL(repo)
	}
	if r.Folded {
		return `COALESCE((SELECT CASE WHEN lr.lead_agent_id IS NULL THEN lr.owner_agent_id ELSE NULLIF(lr.lead_agent_id,'') END FROM repos lr WHERE lr.id=` + repo + `),'')`
	}
	return `COALESCE((SELECT CASE WHEN rl.repo_id IS NULL THEN ro.owner_agent_id ELSE rl.agent_id END
		FROM repos ro LEFT JOIN repo_leads rl ON rl.repo_id=ro.id WHERE ro.id=` + repo + `),'')`
}

// repoLayout is the Repo layout of this store. Once migrate has run, the repo
// columns exist, so a reader that runs later does not ask the schema.
func (s *Store) RepoLayout() (RepoSchema, error) {
	if s.repoFolded.Load() {
		return RepoSchema{Folded: true, Mergers: true, Unified: true}, nil
	}
	return RepoSchemaOf(s.db)
}

// explicitLeads selects the Repos whose lead an owner set to one Agent. The
// Repos that follow their owner are not in it.
func (r RepoSchema) ExplicitLeads() string {
	if r.Folded {
		return `SELECT id FROM repos WHERE lead_agent_id=?`
	}
	return `SELECT repo_id FROM repo_leads WHERE agent_id=?`
}

// live is the predicate for a Repo that is not archived, on the repos row in
// the query it is used in.
func (r RepoSchema) Live() string {
	if r.Folded {
		return `archived=0`
	}
	return `NOT EXISTS(SELECT 1 FROM archived_repos ar WHERE ar.repo_id=repos.id)`
}

// MergerAgentSQL is true when the session alias runs as a merger Agent.
func MergerAgentSQL(alias string) string {
	return dborg.MergerAgentSQL(alias)
}

// RegisteredMergerSQL is a merger Agent with a live registration.
func RegisteredMergerSQL(alias string) string {
	return dborg.RegisteredMergerSQL(alias)
}

func OrgPairs(q Querier, query string, args ...any) (map[string]string, error) {
	return dborg.Pairs(q, query, args...)
}

func RepoTopAgentQ(q Querier, repo string) (string, error) {
	return dborg.RepoTopAgent(q, repo)
}

func AgentLeadSessionQ(q Querier, agent string) (string, error) {
	return dborg.AgentLeadSession(q, agent)
}

// IsLeadSessionQ says whether a session is the lead's: only the Agent's pinned
// lead session is. A lead Agent with no pin has no lead session, so none of its
// sessions leads. The pin wins even when the session now belongs to another
// Agent node, so a split lead session is never redirected away from itself.
func IsLeadSessionQ(q Querier, lead, session string) (bool, error) {
	if lead == "" || session == "" {
		return false, nil
	}
	pin, err := AgentLeadSessionQ(q, lead)
	if err != nil {
		return false, err
	}
	return pin != "" && pin == session, nil
}

// LiveLeadSessionQ picks a live session of a lead: not over its limit first,
// and never one that waits for its user's answer.
func LiveLeadSessionQ(q Querier, agent, repo string, now time.Time) (id, name string, err error) {
	return dborg.LiveLeadSession(q, agent, repo, now.Unix())
}

// LeadPin is a lead Agent's pinned lead session as a message to the lead reads
// it. exists is false with no pin, or a pin that is archived or replaced.
type LeadPin struct {
	// name is the Agent's display name.
	Session, Name                    string
	Exists, Online, Waiting, Limited bool
}

func LeadPinInfoQ(q Querier, agent string, now time.Time) (p LeadPin, err error) {
	got, err := dborg.LeadPinOf(q, agent, now.Unix())
	if err == sql.ErrNoRows {
		return LeadPin{}, nil
	}
	p = LeadPin{Session: got.Session, Name: got.Name, Exists: got.Exists, Online: got.Online, Waiting: got.Waiting, Limited: got.Limited}
	return p, err
}

// LeadPick is the session a redirect goes to.
type LeadPick struct {
	ID, Name string
	// fallback is true when the pinned session waits for its user, so a live
	// session of the lead takes the request instead. With ready false it says
	// the pin waits and no other live session can take the request.
	Fallback bool
	// noLead is true when the lead Agent has no pinned session. Nothing leads,
	// so the request is delivered as addressed.
	NoLead bool
}

// RedirectLeadSessionQ picks the session a redirected request goes to. A
// pinned lead session takes it even when offline, queued for its wake. A
// pinned session that waits for its user is skipped for another live session
// of the lead. ready is false when the pin waits and no other live session can
// take the request, or when the lead has no pinned session at all; the
// returned pick marks which.
func RedirectLeadSessionQ(q Querier, agent, repo string, now time.Time) (pick LeadPick, ready bool, err error) {
	pin, err := LeadPinInfoQ(q, agent, now)
	if err != nil {
		return pick, false, err
	}
	if !pin.Exists {
		return LeadPick{NoLead: true}, false, nil
	}
	if !pin.Online || (!pin.Waiting && !pin.Limited) {
		return LeadPick{ID: pin.Session, Name: pin.Name}, true, nil
	}
	// A pinned session that waits for its user or is over its limit gives way
	// to another live session of the lead, which is not told that it leads.
	id, name, err := LiveLeadSessionQ(q, agent, repo, now)
	if err == sql.ErrNoRows {
		if pin.Waiting {
			return LeadPick{Fallback: true}, false, nil
		}
		return LeadPick{ID: pin.Session, Name: pin.Name}, true, nil
	}
	return LeadPick{ID: id, Name: name, Fallback: true}, true, err
}

// ResolveLeadSession picks the session of a lead that gets a message: the
// pinned session, then a live one, then the newest in the Repo, then the
// newest. A pinned session that waits for its user gives way to another live
// session of the lead, but still receives an addressed message when none is
// live.
func ResolveLeadSession(q Querier, agent, repo string, now time.Time) (string, error) {
	pin, err := LeadPinInfoQ(q, agent, now)
	if err != nil {
		return "", err
	}
	if pin.Exists && (!pin.Online || (!pin.Waiting && !pin.Limited)) {
		return pin.Session, nil
	}
	if id, _, err := LiveLeadSessionQ(q, agent, repo, now); err != sql.ErrNoRows {
		return id, err
	}
	if pin.Exists {
		return pin.Session, nil
	}
	return dborg.LeadFallbackSession(q, agent, repo)
}

type RepoRef struct{ ID, Name string }

func LedReposQ(q Querier, agent string) ([]RepoRef, error) {
	repos, err := dborg.LedRepos(q, agent)
	if err != nil {
		return nil, err
	}
	var out []RepoRef
	for _, r := range repos {
		out = append(out, RepoRef{ID: r.ID, Name: r.Name})
	}
	return out, nil
}

func SessionLeadsNamedRepoQ(q Querier, name, agent, session string) (bool, error) {
	repos, err := dborg.ReposNamed(q, name)
	if err != nil {
		return false, err
	}
	for _, repo := range repos {
		top, err := RepoTopAgentQ(q, repo)
		if err != nil {
			return false, err
		}
		if top != agent {
			continue
		}
		if same, err := IsLeadSessionQ(q, top, session); err != nil || same {
			return same, err
		}
	}
	return false, nil
}

// LeadAddressSessionQ resolves a repo: address to its lead's session.
func LeadAddressSessionQ(q Querier, name string, now time.Time) (string, error) {
	const kind = "repo"
	found, err := dborg.ReposNamedWithLeads(q, name)
	if err != nil {
		return "", err
	}
	switch {
	case len(found) == 0:
		return "", reject("unknown %s %q", kind, name)
	case len(found) > 1:
		return "", reject("ambiguous %s %q; use its ID", kind, name)
	case found[0].Lead == "":
		return "", reject("%s %s has no lead", kind, name)
	}
	a := found[0]
	session, err := ResolveLeadSession(q, a.Lead, a.ID, now)
	if err == sql.ErrNoRows {
		return "", reject("%s %s lead has no session", kind, name)
	}
	return session, err
}

// storedLead lives in internal/org.
