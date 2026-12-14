package org

import (
	"database/sql"
	"encoding/json"
	"time"
)

// The org tree is how the gateway learns who reports to whom (decision 0160).

type MergerLeads map[string]string

// LoadMergerLeads uses the same tree as the session view, then checks all
// candidate parents together so the number of reads does not grow per merger.
func LoadMergerLeads(q Querier, caller string) (MergerLeads, error) {
	query := `SELECT DISTINCT s.id,COALESCE(s.agent_id,''),COALESCE(s.repo_id,'')
		FROM delivery_step_tasks t CROSS JOIN delivery_changes c ON c.id=t.change_id
		JOIN sessions s ON s.id=c.caller LEFT JOIN agents a ON a.id=s.agent_id
		WHERE t.step IN ('accept','review') AND (COALESCE(a.role,'')='merger' OR EXISTS(SELECT 1 FROM repos r WHERE r.merger_session=s.id))`
	var args []any
	if caller != "" {
		query = `SELECT s.id,COALESCE(s.agent_id,''),COALESCE(s.repo_id,'') FROM sessions s
			LEFT JOIN agents a ON a.id=s.agent_id WHERE s.id=?
			AND (COALESCE(a.role,'')='merger' OR EXISTS(SELECT 1 FROM repos r WHERE r.merger_session=s.id))`
		args = append(args, caller)
	}
	return loadMergerLeads(q, query, args...)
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
	return loadMergerLeads(q, `SELECT s.id,COALESCE(s.agent_id,''),COALESCE(s.repo_id,'') FROM sessions s
		LEFT JOIN agents a ON a.id=s.agent_id WHERE s.id IN (SELECT value FROM json_each(?))
		AND (COALESCE(a.role,'')='merger' OR EXISTS(SELECT 1 FROM repos r WHERE r.merger_session=s.id))`, string(raw))
}

func loadMergerLeads(q Querier, query string, args ...any) (MergerLeads, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	var mergers []PlaceSession
	for rows.Next() {
		var p PlaceSession
		if err := rows.Scan(&p.ID, &p.Agent, &p.Repo); err != nil {
			rows.Close()
			return nil, err
		}
		mergers = append(mergers, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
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
	var validated string
	err = q.QueryRow(`SELECT json_group_object(j.key,COALESCE(s.id,'')) FROM json_each(?) j
		LEFT JOIN sessions s ON s.id=j.value AND s.worker='' AND s.harness NOT IN ('owner','bot','cto')`, string(data)).Scan(&validated)
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal([]byte(validated), &parents)
	return parents, err
}

var repoTopAgentSQL = `SELECT ` + repoTopAgentExpr + ` FROM repos WHERE id=?`

// RepoSchema is the Repo layout of one store. A store from before the repo fold
// keeps a Repo's lead in repo_leads and its archive flag in archived_repos; one
// from before the org fold keeps owner_agent_id too. The shipped migration steps
// that place Agents or check scopes run on such a store, so they ask this which
// columns exist. Runtime readers use the columns directly.
type RepoSchema struct{ Folded, Mergers, Unified bool }

func RepoSchemaOf(q Querier) (RepoSchema, error) {
	var hasLead, hasMerger, hasOwner int
	err := q.QueryRow(`SELECT COUNT(*) FILTER (WHERE name='lead_agent_id'), COUNT(*) FILTER (WHERE name='merger_session'), COUNT(*) FILTER (WHERE name='owner_agent_id') FROM pragma_table_info('repos')`).Scan(&hasLead, &hasMerger, &hasOwner)
	return RepoSchema{Folded: hasLead > 0, Mergers: hasMerger > 0, Unified: hasLead > 0 && hasOwner == 0}, err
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
	return `EXISTS(SELECT 1 FROM agents ma WHERE ma.id=` + alias + `.agent_id AND ma.role='merger')`
}

// RegisteredMergerSQL is a merger Agent with a live registration.
func RegisteredMergerSQL(alias string) string {
	return `(` + MergerAgentSQL(alias) + ` AND EXISTS(SELECT 1 FROM repos pm WHERE pm.merger_session=` + alias + `.id))`
}

func OrgPairs(q Querier, query string, args ...any) (map[string]string, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

func OrgValue(q Querier, query string, args ...any) (string, error) {
	var v string
	err := q.QueryRow(query, args...).Scan(&v)
	if err == sql.ErrNoRows {
		err = nil
	}
	return v, err
}

func RepoTopAgentQ(q Querier, repo string) (string, error) {
	return OrgValue(q, repoTopAgentSQL, repo)
}

func AgentLeadSessionQ(q Querier, agent string) (string, error) {
	return OrgValue(q, `SELECT COALESCE(lead_session,'') FROM agents WHERE id=?`, agent)
}

func RepoNameQ(q Querier, repo string) (string, error) {
	name, err := OrgValue(q, `SELECT display_name FROM repos WHERE id=?`, repo)
	if name == "" && err == nil {
		name = repo
	}
	return name, err
}

func SessionIsMergerQ(q Querier, session string) (bool, error) {
	var merger bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions s JOIN agents a ON a.id=s.agent_id WHERE s.id=? AND a.role='merger')`, session).Scan(&merger)
	return merger, err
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
	err = q.QueryRow(`SELECT s.id,a.display_name FROM sessions s JOIN agents a ON a.id=s.agent_id
		WHERE s.agent_id=? AND s.online=1 AND s.archived_at=0 AND s.replaced_by='' AND s.worker='' AND s.harness NOT IN ('owner','cto') AND a.role<>'merger'
		AND COALESCE(s.waiting,'')=''
		ORDER BY CASE WHEN s.limited_until>? THEN 1 ELSE 0 END,CASE WHEN s.id=COALESCE(a.lead_session,'') THEN 0 ELSE 1 END,
		CASE WHEN s.repo_id=? THEN 0 ELSE 1 END,s.last_seen DESC,s.id LIMIT 1`, agent, now.Unix(), repo).Scan(&id, &name)
	return
}

// LeadPin is a lead Agent's pinned lead session as a message to the lead reads
// it. exists is false with no pin, or a pin that is archived or replaced.
type LeadPin struct {
	// name is the Agent's display name.
	Session, Name                    string
	Exists, Online, Waiting, Limited bool
}

func LeadPinInfoQ(q Querier, agent string, now time.Time) (p LeadPin, err error) {
	err = q.QueryRow(`SELECT COALESCE(a.lead_session,''),COALESCE(NULLIF(a.display_name,''),a.id),s.id IS NOT NULL,
		COALESCE(s.online,0)<>0,COALESCE(s.waiting,'')<>'',COALESCE(s.limited_until,0)>?
		FROM agents a LEFT JOIN sessions s ON s.id=a.lead_session AND s.archived_at=0 AND s.replaced_by=''
		WHERE a.id=?`, now.Unix(), agent).Scan(&p.Session, &p.Name, &p.Exists, &p.Online, &p.Waiting, &p.Limited)
	if err == sql.ErrNoRows {
		return LeadPin{}, nil
	}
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
	// noQuota is true when the pinned session's model has no quota left. The
	// request is delivered as addressed, and resetsAt says when quota returns.
	NoQuota  bool
	ResetsAt int64
}

// LeadQuotaReader says whether a lead session has no quota left, and when its
// window resets (leadQuotaOut in lead_quota.go).
type LeadQuotaReader func(session string) (resetsAt int64, out bool)

// RedirectLeadSessionQ picks the session a redirected request goes to. A
// pinned lead session takes it even when offline, queued for its wake. A
// pinned session that waits for its user is skipped for another live session
// of the lead. A pinned session whose model has no quota left never takes it,
// and no other session of the lead stands in: the request goes to the member
// as addressed. ready is false when the pin waits and no other live session can
// take the request, when the pin has no quota, or when the lead has no pinned
// session at all; the returned pick marks which.
func RedirectLeadSessionQ(q Querier, agent, repo string, now time.Time, quota LeadQuotaReader) (pick LeadPick, ready bool, err error) {
	pin, err := LeadPinInfoQ(q, agent, now)
	if err != nil {
		return pick, false, err
	}
	if !pin.Exists {
		return LeadPick{NoLead: true}, false, nil
	}
	if resetsAt, out := quota(pin.Session); out {
		return LeadPick{NoQuota: true, ResetsAt: resetsAt}, false, nil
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
	pick := func(where string, args ...any) (string, error) {
		var id string
		err := q.QueryRow(`SELECT s.id FROM sessions s JOIN agents a ON a.id=s.agent_id WHERE `+where+` ORDER BY s.last_seen DESC,s.id LIMIT 1`, args...).Scan(&id)
		return id, err
	}
	base := `s.agent_id=? AND s.worker='' AND s.archived_at=0 AND s.replaced_by='' AND s.harness NOT IN ('owner','cto') AND a.role<>'merger'`
	if repo != "" {
		if id, err := pick(base+` AND s.repo_id=?`, agent, repo); err == nil {
			return id, nil
		} else if err != sql.ErrNoRows {
			return "", err
		}
	}
	return pick(base, agent)
}

type RepoRef struct{ ID, Name string }

func LedReposQ(q Querier, agent string) ([]RepoRef, error) {
	rows, err := q.Query(`SELECT id,display_name FROM repos WHERE archived=0 AND `+repoTopAgentExpr+`=? ORDER BY id`, agent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RepoRef
	for rows.Next() {
		var r RepoRef
		if err := rows.Scan(&r.ID, &r.Name); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func SessionLeadsNamedRepoQ(q Querier, name, agent, session string) (bool, error) {
	repos, err := OrgPairs(q, `SELECT id,id FROM repos WHERE (id=? OR display_name=? COLLATE NOCASE) AND archived=0`, name, name)
	if err != nil {
		return false, err
	}
	for repo := range repos {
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
	rows, err := q.Query(`SELECT id,`+repoTopAgentExpr+` FROM repos WHERE (id=? OR display_name=? COLLATE NOCASE) AND archived=0`, name, name)
	if err != nil {
		return "", err
	}
	type address struct{ id, lead string }
	var found []address
	for rows.Next() {
		var a address
		if err := rows.Scan(&a.id, &a.lead); err != nil {
			rows.Close()
			return "", err
		}
		found = append(found, a)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return "", err
	}
	switch {
	case len(found) == 0:
		return "", reject("unknown %s %q", kind, name)
	case len(found) > 1:
		return "", reject("ambiguous %s %q; use its ID", kind, name)
	case found[0].lead == "":
		return "", reject("%s %s has no lead", kind, name)
	}
	a := found[0]
	session, err := ResolveLeadSession(q, a.lead, a.id, now)
	if err == sql.ErrNoRows {
		return "", reject("%s %s lead has no session", kind, name)
	}
	return session, err
}

// storedLead lives in internal/org.
