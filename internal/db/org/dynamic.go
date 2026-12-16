package org

import (
	"database/sql"
	"errors"
)

// The statements in this file are built at run time from a clause the caller
// chooses, or run on a caller that offers only Query, QueryRow and Exec. sqlc
// cannot type either, so they are written by hand (decision 0233).

// Queryer is a store that reads rows: the gateway's engine, a *sql.DB or a
// *sql.Tx.
type Queryer interface {
	QueryRow(query string, args ...any) *sql.Row
	Query(query string, args ...any) (*sql.Rows, error)
}

// RowQueryer is a caller that reads one row. The gateway passes its own narrow
// rower to these statements, so they cannot use sqlc's DBTX.
type RowQueryer interface {
	QueryRow(query string, args ...any) *sql.Row
}

// Execer is a caller that runs one statement, such as the gateway's own narrow
// writer.
type Execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// StateValue returns the value of key from gateway_state, and false when it is
// not set.
func StateValue(q RowQueryer, key string) (string, bool, error) {
	var v string
	err := q.QueryRow(`SELECT value FROM gateway_state WHERE key=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return v, err == nil, err
}

// PutState writes key to gateway_state. updatedAt is a Unix nanosecond stamp.
func PutState(q Execer, key, value string, updatedAt int64) error {
	_, err := q.Exec(`INSERT INTO gateway_state(key,value,updated_at) VALUES(?,?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`, key, value, updatedAt)
	return err
}

// SessionName returns the stored name of a session, or sql.ErrNoRows.
func SessionName(q RowQueryer, id string) (string, error) {
	var name string
	err := q.QueryRow(`SELECT COALESCE(NULLIF(s.name,''),s.id) FROM sessions s WHERE s.id=?`, id).Scan(&name)
	return name, err
}

// Pairs reads two columns into a map. The query is the caller's, so sqlc cannot
// type it.
func Pairs(q Queryer, query string, args ...any) (map[string]string, error) {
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

// RepoExists tests a repo named id where live is the caller's layout predicate
// on the repos row. The predicate is built at run time from the columns the
// store has, so sqlc cannot type it.
func RepoExists(q RowQueryer, id, live string) (bool, error) {
	var ok bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM repos WHERE id=? AND `+live+`)`, id).Scan(&ok)
	return ok, err
}

// ReposOwnedOrLedLegacy lists the repos the agent owns or leads in the layout
// before the Repo fold, where the lead is a repo_leads row. The second half is
// the layout's own select, so sqlc cannot type the statement.
func ReposOwnedOrLedLegacy(q Queryer, agent, explicitLeads string) ([]string, error) {
	rows, err := q.Query(`SELECT id FROM repos WHERE owner_agent_id=? UNION `+explicitLeads, agent, agent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []string{}
	for rows.Next() {
		var repo string
		if err := rows.Scan(&repo); err != nil {
			return nil, err
		}
		list = append(list, repo)
	}
	return list, rows.Err()
}

// GraphRefGateSQL is a scalar subquery that is '1' once the typed Graph is on.
const GraphRefGateSQL = `(SELECT value FROM gateway_state WHERE key='graph_ref_gate')`

// RepoTopAgentOfSQL is the lead of the Repo named by a SQL expression. A NULL
// lead_agent_id follows the owner; an empty string is a cleared lead; any other
// value is the lead.
func RepoTopAgentOfSQL(repo string) string {
	return `COALESCE((SELECT lead_agent_id FROM repos lr WHERE lr.id=` + repo + `),'')`
}

// LeadCandidateOfSQL is the condition, on sessions alias s, that a session may
// be the lead session of the Agent the SQL expression agent names: a lasting
// session of that Agent, not archived or replaced, not the owner, the CTO, a
// bot or a merger.
func LeadCandidateOfSQL(agent string) string {
	return `s.agent_id=` + agent + ` AND s.worker='' AND s.archived_at=0 AND s.replaced_by=''
	AND s.harness NOT IN ('owner','cto','bot')
	AND NOT EXISTS(SELECT 1 FROM repos pm WHERE pm.merger_session=s.id AND pm.merger_session<>'')`
}

// LeadCandidateSQL is LeadCandidateOfSQL for the Agent given as the one
// argument of the statement.
var LeadCandidateSQL = LeadCandidateOfSQL("?")

// LeadingAgentsSQL lists the Agents that lead a live Repo (decision 0205).
var LeadingAgentsSQL = `SELECT agent FROM (
	SELECT ` + RepoTopAgentOfSQL("r.id") + ` AS agent FROM repos r WHERE r.archived=0)
	WHERE agent IS NOT NULL AND agent<>''`

// DrawnLeadSQL is the most recently active candidate session of one Agent, for
// an Agent that has no lead pin.
var DrawnLeadSQL = `SELECT s.id FROM sessions s WHERE ` + LeadCandidateSQL + `
	AND NOT EXISTS(SELECT 1 FROM sessions o WHERE o.agent_id=s.agent_id AND o.online=1 AND o.archived_at=0 AND o.replaced_by='')
	ORDER BY MAX(s.last_active, s.last_seen) DESC, s.id LIMIT 1`

// OrgSessionNameSQL names session x the way the graph lists a session: its
// name, else its harness title.
const OrgSessionNameSQL = `COALESCE(NULLIF(x.name,''),x.title,'')`

// MergerAgentSQL is true when the session alias runs as a merger Agent.
func MergerAgentSQL(alias string) string {
	return `EXISTS(SELECT 1 FROM agents ma WHERE ma.id=` + alias + `.agent_id AND ma.role='merger')`
}

// RegisteredMergerSQL is a merger Agent with a live registration.
func RegisteredMergerSQL(alias string) string {
	return `(` + MergerAgentSQL(alias) + ` AND EXISTS(SELECT 1 FROM repos pm WHERE pm.merger_session=` + alias + `.id))`
}

// DisplayNameTaken tests whether a live identity of kind repo or agent has the
// id or, ignoring case, the display name.
func DisplayNameTaken(q RowQueryer, kind, id, name string) (bool, error) {
	table := "repos"
	if kind == "agent" {
		table = "agents"
	}
	var exists bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM `+table+` WHERE id=? OR display_name=? COLLATE NOCASE)`, id, name).Scan(&exists)
	return exists, err
}

// EndpointLive tests a typed repo or agent endpoint that an edge may attach to.
func EndpointLive(q RowQueryer, kind, id string) (bool, error) {
	table, live := "repos", " AND archived=0"
	if kind == "agent" {
		table, live = "agents", " AND tombstone=0"
	}
	var found bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM `+table+` WHERE id=?`+live+`)`, id).Scan(&found)
	return found, err
}

// DuplicateName is one display name that two live identities share.
type DuplicateName struct{ Name, IDs string }

// DuplicateNames lists the display names in table repos or agents that more
// than one live identity shares, with the ids that share it.
func DuplicateNames(q Queryer, kind string) ([]DuplicateName, error) {
	table, live := "repos", ""
	if kind == "agents" {
		table, live = "agents", " WHERE tombstone=0"
	}
	rows, err := q.Query(`SELECT display_name,group_concat(id, ', ') FROM ` + table + live +
		` GROUP BY display_name COLLATE NOCASE HAVING COUNT(*)>1 ORDER BY display_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DuplicateName
	for rows.Next() {
		var d DuplicateName
		if err := rows.Scan(&d.Name, &d.IDs); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// RepoTops reads the lead Agent of every Repo.
func RepoTops(q Queryer) (map[string]string, error) {
	return Pairs(q, `SELECT r.id,`+RepoTopAgentOfSQL("r.id")+` FROM repos r`)
}

// AgentLeadPins reads every Agent's pinned lead session, empty when it has
// none.
func AgentLeadPins(q Queryer) (map[string]string, error) {
	return Pairs(q, `SELECT id,COALESCE(lead_session,'') FROM agents`)
}

// GraphNodeKind says how a bare name resolves in the graph: component, agent,
// or empty. It is the three lookups GraphKind makes.
func GraphNodeKind(q RowQueryer, name string) (string, error) {
	var exists int64
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM projects WHERE name=? UNION ALL SELECT 1 FROM sessions WHERE repo_project=?
 UNION ALL SELECT 1 FROM charter_values WHERE level='repo' AND scope=?
 UNION ALL SELECT 1 FROM graph_edges WHERE (source=? OR target=?) AND kind<>'reports_to')`,
		name, name, name, name, name).Scan(&exists)
	if err != nil {
		return "", err
	}
	if exists != 0 {
		return "component", nil
	}
	var repo bool
	if err = q.QueryRow(`SELECT EXISTS(SELECT 1 FROM repos WHERE id=? AND `+GraphRefGateSQL+`='1' AND archived=0)`, name).Scan(&repo); err != nil {
		return "", err
	}
	if repo {
		return "component", nil
	}
	var agent bool
	if err = q.QueryRow(`SELECT EXISTS(SELECT 1 FROM agents WHERE id=? AND tombstone=0)`, name).Scan(&agent); err != nil {
		return "", err
	}
	if agent {
		return "agent", nil
	}
	return "", nil
}

// AgentLeadPin is one Agent's lead pin and whether that session is offline
// with its folder gone. It returns sql.ErrNoRows for an unknown Agent.
func AgentLeadPin(q RowQueryer, agent string) (pin string, folderGone bool, err error) {
	err = q.QueryRow(`SELECT COALESCE(a.lead_session,''), COALESCE(p.folder_gone_at<>0 AND p.online=0,0)
		FROM agents a LEFT JOIN sessions p ON p.id=a.lead_session WHERE a.id=?`, agent).Scan(&pin, &folderGone)
	return pin, folderGone, err
}

// ClearAgentLeadSession unpins an Agent's lead session.
func ClearAgentLeadSession(q Execer, agent string) error {
	_, err := q.Exec(`UPDATE agents SET lead_session=NULL WHERE id=?`, agent)
	return err
}

// SetAgentLeadSession pins session as the Agent's lead session.
func SetAgentLeadSession(q Execer, agent, session string) error {
	_, err := q.Exec(`UPDATE agents SET lead_session=? WHERE id=?`, session, agent)
	return err
}

// AgentLeadPinValue reads COALESCE(lead_session,”) of one Agent, or
// sql.ErrNoRows.
func AgentLeadPinValue(q RowQueryer, agent string) (string, error) {
	var pin string
	err := q.QueryRow(`SELECT COALESCE(lead_session,'') FROM agents WHERE id=?`, agent).Scan(&pin)
	return pin, err
}

// LeadCandidateSession picks the session that should lead agent: its current
// pin while that session may lead, else the session that replaced it, then the
// one the owner used last, then the oldest. It returns sql.ErrNoRows when no
// live session may lead.
func LeadCandidateSession(q RowQueryer, agent, pin string) (string, error) {
	var next string
	err := q.QueryRow(`SELECT s.id FROM sessions s WHERE `+LeadCandidateSQL+` AND s.online=1 AND s.stood_down=''
		ORDER BY s.id=? DESC, s.id=COALESCE((SELECT replaced_by FROM sessions WHERE id=?),'') DESC,
		s.owner_used_at DESC, s.created_at, s.id LIMIT 1`, agent, pin, pin).Scan(&next)
	return next, err
}

// LeadSessionStillCandidate says whether pin may still lead agent.
func LeadSessionStillCandidate(q RowQueryer, pin, agent string) (bool, error) {
	var kept bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions s WHERE s.id=? AND `+LeadCandidateSQL+`)`, pin, agent).Scan(&kept)
	return kept, err
}

// MemberSessionToAdopt picks a live member session of a Repo agent leads, so
// the session may lead agent. It returns sql.ErrNoRows when there is none.
func MemberSessionToAdopt(q RowQueryer, agent string) (string, error) {
	var id string
	err := q.QueryRow(`SELECT s.id FROM sessions s JOIN agents a ON a.id=s.agent_id
		WHERE s.repo_id IN (SELECT id FROM repos WHERE archived=0 AND `+RepoTopAgentOfSQL("repos.id")+`=?)
		AND `+LeadCandidateOfSQL("a.id")+` AND s.online=1 AND s.stood_down=''
		AND a.tombstone=0 AND a.role NOT IN ('cto','bot','merger') AND a.id NOT IN (`+LeadingAgentsSQL+`)
		ORDER BY s.owner_used_at DESC, s.created_at, s.id LIMIT 1`, agent).Scan(&id)
	return id, err
}

// AssignSessionAgent gives a session an Agent.
func AssignSessionAgent(q Execer, session, agent string) error {
	_, err := q.Exec(`UPDATE sessions SET agent_id=? WHERE id=?`, agent, session)
	return err
}

// AssignUnassignedSessionAgent gives a session an Agent only while it has none.
func AssignUnassignedSessionAgent(q Execer, session, agent string) error {
	_, err := q.Exec(`UPDATE sessions SET agent_id=? WHERE id=? AND agent_id IS NULL`, agent, session)
	return err
}

// SessionAgent returns a session's Agent, empty when it has none.
func SessionAgent(q RowQueryer, session string) (string, error) {
	var agent string
	err := q.QueryRow(`SELECT COALESCE(agent_id,'') FROM sessions WHERE id=?`, session).Scan(&agent)
	return agent, err
}

// AgentsFollowingGoneLead lists the Agents a session may unstick when the
// session comes online: the Agents whose lead session is offline with its
// folder gone, where the session holds one of them or works in the Repo its
// lead Agent leads.
func AgentsFollowingGoneLead(q Queryer, session string) ([]string, error) {
	return StringList(q, `SELECT a.id FROM sessions s
		JOIN agents a ON a.id=s.agent_id OR a.id=(SELECT lead_agent_id FROM repos WHERE id=s.repo_id)
		JOIN sessions p ON p.id=a.lead_session
		WHERE s.id=? AND p.folder_gone_at<>0 AND p.online=0`, session)
}

// AgentsPinnedTo lists the Agents whose lead session is session.
func AgentsPinnedTo(q Queryer, session string) ([]string, error) {
	return StringList(q, `SELECT id FROM agents WHERE lead_session=?`, session)
}

// StringList runs a one-column statement. It closes the rows before it
// returns, so the caller may write in the same transaction.
func StringList(q Queryer, query string, args ...any) ([]string, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// OfflineLead is an offline lead session of one machine.
type OfflineLead struct {
	SessionID, Cwd string
	FolderGone     bool
}

// OfflineLeads lists the offline lead sessions of one machine, which only that
// machine can check for a folder.
func OfflineLeads(q Queryer, nodeID string) ([]OfflineLead, error) {
	rows, err := q.Query(`SELECT DISTINCT p.id, p.cwd, p.folder_gone_at<>0 FROM agents a JOIN sessions p ON p.id=a.lead_session
		WHERE a.id<>'cto' AND p.node_id=? AND p.online=0 AND p.cwd<>'' AND p.archived_at=0 AND p.replaced_by=''`, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OfflineLead
	for rows.Next() {
		var l OfflineLead
		if err := rows.Scan(&l.SessionID, &l.Cwd, &l.FolderGone); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// SetLeadFolderGone records whether a machine found the folder of one of its
// offline lead sessions gone. It reports whether the row changed.
func SetLeadFolderGone(q Execer, session, nodeID string, gone bool, at int64) (bool, error) {
	res, err := q.Exec(`UPDATE sessions SET folder_gone_at=? WHERE id=? AND node_id=? AND online=0 AND (folder_gone_at<>0)<>?
		AND EXISTS(SELECT 1 FROM agents WHERE lead_session=sessions.id)`, at, session, nodeID, gone)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n != 0, err
}

// AgentLeadsAnything says whether an Agent is in LeadingAgentsSQL.
func AgentLeadsAnything(q RowQueryer, agent string) (bool, error) {
	var leads bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM (`+LeadingAgentsSQL+`) WHERE agent=?)`, agent).Scan(&leads)
	return leads, err
}

// LeadHeld says whether a lead Agent has a lead session that a new session
// must not take the Agent from.
func LeadHeld(q RowQueryer, agent, excludeSession string) (bool, error) {
	var held bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM agents a JOIN sessions s ON s.id=a.lead_session
		WHERE a.id=? AND s.id<>? AND s.agent_id=a.id AND s.archived_at=0 AND s.replaced_by='' AND s.stood_down='' AND s.folder_gone_at=0)`,
		agent, excludeSession).Scan(&held)
	return held, err
}

// UpsertMemberAgent makes member a live Agent with no role, keeping its
// creation time when it exists.
func UpsertMemberAgent(q Execer, member string, now int64) error {
	_, err := q.Exec(`INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES(?,?,'',?,?,0)
		ON CONFLICT(id) DO UPDATE SET tombstone=0,updated_at=excluded.updated_at`, member, member, now, now)
	return err
}

// MemberAgentExists says whether cand may be the member Agent of a Repo led by
// leadAgent.
func MemberAgentExists(q RowQueryer, cand, leadAgent string) (bool, error) {
	isMember := `a.tombstone=0 AND a.role NOT IN ('cto','bot','merger') AND a.id<>? AND a.id NOT IN (` + LeadingAgentsSQL + `)`
	var ok bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM agents a WHERE a.id=? AND `+isMember+`)`, cand, leadAgent).Scan(&ok)
	return ok, err
}

// MemberAgentOfRepo returns another Agent already working in the Repo that
// leads nothing, or sql.ErrNoRows.
func MemberAgentOfRepo(q RowQueryer, repoID, leadAgentID string) (string, error) {
	isMember := `a.tombstone=0 AND a.role NOT IN ('cto','bot','merger') AND a.id<>? AND a.id NOT IN (` + LeadingAgentsSQL + `)`
	var existing string
	err := q.QueryRow(`SELECT a.id FROM agents a JOIN sessions s ON s.agent_id=a.id
		WHERE s.repo_id=? AND s.worker='' AND `+isMember+` ORDER BY a.id LIMIT 1`, repoID, leadAgentID).Scan(&existing)
	return existing, err
}

// RepoLeadAgent reads the Repo's lead Agent, empty when it has none, and
// sql.ErrNoRows for an unknown Repo.
func RepoLeadAgent(q RowQueryer, repoID string) (string, error) {
	var lead string
	err := q.QueryRow(`SELECT COALESCE(lead_agent_id,'') FROM repos WHERE id=?`, repoID).Scan(&lead)
	return lead, err
}

// SessionRepo is a session and the Repo it works in.
type SessionRepo struct{ ID, Repo string }

// UnassignedSessions lists the lasting sessions with no Agent that match the
// caller's where clause on the sessions row.
func UnassignedSessions(q Queryer, where string, args ...any) ([]SessionRepo, error) {
	rows, err := q.Query(`SELECT id, repo_id FROM sessions WHERE worker='' AND agent_id IS NULL AND repo_id IS NOT NULL AND repo_id<>'' AND `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionRepo
	for rows.Next() {
		var p SessionRepo
		if err := rows.Scan(&p.ID, &p.Repo); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SessionAgentAndRepo reads the Agent and Repo a session holds, empty when it
// holds none.
func SessionAgentAndRepo(q RowQueryer, session string) (agent, repo string, err error) {
	err = q.QueryRow(`SELECT COALESCE(agent_id,''),COALESCE(repo_id,'') FROM sessions WHERE id=?`, session).Scan(&agent, &repo)
	return agent, repo, err
}

// RepoTopAgentLive reads the lead of a live Repo, empty when it has none, and
// sql.ErrNoRows for an unknown or archived Repo.
func RepoTopAgentLive(q RowQueryer, id string) (string, error) {
	var lead string
	err := q.QueryRow(`SELECT `+RepoTopAgentOfSQL("repos.id")+` FROM repos WHERE id=? AND archived=0`, id).Scan(&lead)
	return lead, err
}

// LeadBelongsInRepo says whether a lead Agent already leads or works in the
// Repo.
func LeadBelongsInRepo(q RowQueryer, repo string, lead any) (bool, error) {
	var belongs bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM repos WHERE id=? AND lead_agent_id=? UNION ALL SELECT 1 FROM sessions WHERE repo_id=? AND agent_id=?)`,
		repo, lead, repo, lead).Scan(&belongs)
	return belongs, err
}

// SetRepoLead writes the Repo's lead Agent. A nil lead clears it.
func SetRepoLead(q Execer, repo string, lead any) error {
	_, err := q.Exec(`UPDATE repos SET lead_agent_id=? WHERE id=?`, lead, repo)
	return err
}

// RepoLeadAndSession reads a Repo's lead Agent and that Agent's lead session.
func RepoLeadAndSession(q RowQueryer, id string) (lead, session sql.NullString, err error) {
	err = q.QueryRow(`SELECT `+RepoTopAgentOfSQL("repos.id")+`,
		(SELECT a.lead_session FROM agents a WHERE a.id=`+RepoTopAgentOfSQL("repos.id")+`) FROM repos WHERE id=?`, id).Scan(&lead, &session)
	return lead, session, err
}

// AgentLeadSessionOf reads the lead pin of a live Agent. It returns
// sql.ErrNoRows for an unknown or tombstoned Agent, and a NULL for no pin.
func AgentLeadSessionOf(q RowQueryer, agent string) (sql.NullString, error) {
	var lead sql.NullString
	err := q.QueryRow(`SELECT lead_session FROM agents WHERE id=? AND tombstone=0`, agent).Scan(&lead)
	return lead, err
}

// MergerSession is a session that runs a Repo's merger.
type MergerSession struct{ ID, Agent, Repo string }

// MergerLeadSessions lists the merger sessions whose parent LoadMergerLeads
// needs: every one, or only caller.
func MergerLeadSessions(q Queryer, caller string) ([]MergerSession, error) {
	if caller != "" {
		return mergeSessions(q, `SELECT s.id,COALESCE(s.agent_id,''),COALESCE(s.repo_id,'') FROM sessions s
			LEFT JOIN agents a ON a.id=s.agent_id WHERE s.id=?
			AND (COALESCE(a.role,'')='merger' OR EXISTS(SELECT 1 FROM repos r WHERE r.merger_session=s.id))`, caller)
	}
	return mergeSessions(q, `SELECT DISTINCT s.id,COALESCE(s.agent_id,''),COALESCE(s.repo_id,'')
		FROM delivery_step_tasks t CROSS JOIN delivery_changes c ON c.id=t.change_id
		JOIN sessions s ON s.id=c.caller LEFT JOIN agents a ON a.id=s.agent_id
		WHERE t.step IN ('accept','review') AND (COALESCE(a.role,'')='merger' OR EXISTS(SELECT 1 FROM repos r WHERE r.merger_session=s.id))`)
}

// MergerLeadSessionsOfCallers lists the merger sessions among callers.
func MergerLeadSessionsOfCallers(q Queryer, callersJSON string) ([]MergerSession, error) {
	return mergeSessions(q, `SELECT s.id,COALESCE(s.agent_id,''),COALESCE(s.repo_id,'') FROM sessions s
		LEFT JOIN agents a ON a.id=s.agent_id WHERE s.id IN (SELECT value FROM json_each(?))
		AND (COALESCE(a.role,'')='merger' OR EXISTS(SELECT 1 FROM repos r WHERE r.merger_session=s.id))`, callersJSON)
}

func mergeSessions(q Queryer, query string, args ...any) ([]MergerSession, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MergerSession
	for rows.Next() {
		var s MergerSession
		if err := rows.Scan(&s.ID, &s.Agent, &s.Repo); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ValidatedSessionParents keeps only the parents that name a lasting session,
// so a merger's place never follows a worker or an owner session.
func ValidatedSessionParents(q RowQueryer, parentsJSON string) (string, error) {
	var validated string
	err := q.QueryRow(`SELECT json_group_object(j.key,COALESCE(s.id,'')) FROM json_each(?) j
		LEFT JOIN sessions s ON s.id=j.value AND s.worker='' AND s.harness NOT IN ('owner','bot','cto')`, parentsJSON).Scan(&validated)
	return validated, err
}

// RepoColumns reports the Repo layout of one store: whether it has the folded
// lead column, the merger column and no owner column.
func RepoColumns(q RowQueryer) (lead, merger, owner bool, err error) {
	var hasLead, hasMerger, hasOwner int64
	err = q.QueryRow(`SELECT COUNT(*) FILTER (WHERE name='lead_agent_id'), COUNT(*) FILTER (WHERE name='merger_session'), COUNT(*) FILTER (WHERE name='owner_agent_id') FROM pragma_table_info('repos')`).
		Scan(&hasLead, &hasMerger, &hasOwner)
	return hasLead > 0, hasMerger > 0, hasOwner > 0, err
}

// Value runs a one-row one-column statement the caller wrote, and reads a
// missing row as the empty string.
func Value(q RowQueryer, query string, args ...any) (string, error) {
	var v string
	err := q.QueryRow(query, args...).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return v, err
}

// RepoTopAgent reads a Repo's lead Agent, empty when it has none.
func RepoTopAgent(q RowQueryer, repo string) (string, error) {
	return Value(q, `SELECT `+RepoTopAgentOfSQL("repos.id")+` FROM repos WHERE id=?`, repo)
}

// AgentLeadSession reads COALESCE(lead_session,”) of an Agent, empty when it
// has no pin or does not exist.
func AgentLeadSession(q RowQueryer, agent string) (string, error) {
	return Value(q, `SELECT COALESCE(lead_session,'') FROM agents WHERE id=?`, agent)
}

// LiveLeadSession picks a live session of a lead: not over its limit first,
// and never one that waits for its user's answer.
func LiveLeadSession(q RowQueryer, agent, repo string, now int64) (id, name string, err error) {
	err = q.QueryRow(`SELECT s.id,a.display_name FROM sessions s JOIN agents a ON a.id=s.agent_id
		WHERE s.agent_id=? AND s.online=1 AND s.archived_at=0 AND s.replaced_by='' AND s.worker='' AND s.harness NOT IN ('owner','cto') AND a.role<>'merger'
		AND COALESCE(s.waiting,'')=''
		ORDER BY CASE WHEN s.limited_until>? THEN 1 ELSE 0 END,CASE WHEN s.id=COALESCE(a.lead_session,'') THEN 0 ELSE 1 END,
		CASE WHEN s.repo_id=? THEN 0 ELSE 1 END,s.last_seen DESC,s.id LIMIT 1`, agent, now, repo).Scan(&id, &name)
	return id, name, err
}

// LeadPin is a lead Agent's pinned lead session as a message to the lead reads
// it.
type LeadPin struct {
	Session, Name                    string
	Exists, Online, Waiting, Limited bool
}

// LeadPinOf reads an Agent's lead pin with the state the redirect rule reads.
func LeadPinOf(q RowQueryer, agent string, now int64) (LeadPin, error) {
	var p LeadPin
	err := q.QueryRow(`SELECT COALESCE(a.lead_session,''),COALESCE(NULLIF(a.display_name,''),a.id),s.id IS NOT NULL,
		COALESCE(s.online,0)<>0,COALESCE(s.waiting,'')<>'',COALESCE(s.limited_until,0)>?
		FROM agents a LEFT JOIN sessions s ON s.id=a.lead_session AND s.archived_at=0 AND s.replaced_by=''
		WHERE a.id=?`, now, agent).Scan(&p.Session, &p.Name, &p.Exists, &p.Online, &p.Waiting, &p.Limited)
	return p, err
}

// LeadFallbackSession picks the newest lasting session of a lead Agent, in its
// Repo first.
func LeadFallbackSession(q RowQueryer, agent, repo string) (string, error) {
	where := `s.agent_id=? AND s.worker='' AND s.archived_at=0 AND s.replaced_by='' AND s.harness NOT IN ('owner','cto') AND a.role<>'merger'`
	pick := func(query string, args ...any) (string, error) {
		var id string
		err := q.QueryRow(`SELECT s.id FROM sessions s JOIN agents a ON a.id=s.agent_id WHERE `+query+` ORDER BY s.last_seen DESC,s.id LIMIT 1`, args...).Scan(&id)
		return id, err
	}
	if repo != "" {
		id, err := pick(where+` AND s.repo_id=?`, agent, repo)
		if err == nil || !errors.Is(err, sql.ErrNoRows) {
			return id, err
		}
	}
	return pick(where, agent)
}

// RepoRef is a Repo's ID and display name.
type RepoRef struct{ ID, Name string }

// LedRepos lists the live Repos an Agent leads.
func LedRepos(q Queryer, agent string) ([]RepoRef, error) {
	rows, err := q.Query(`SELECT id,display_name FROM repos WHERE archived=0 AND `+RepoTopAgentOfSQL("repos.id")+`=? ORDER BY id`, agent)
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

// ReposNamed lists the live Repos named by id or, ignoring case, display name.
func ReposNamed(q Queryer, name string) ([]string, error) {
	return StringList(q, `SELECT id FROM repos WHERE (id=? OR display_name=? COLLATE NOCASE) AND archived=0`, name, name)
}

// RepoLeadRef is a live Repo and its lead Agent.
type RepoLeadRef struct{ ID, Lead string }

// ReposNamedWithLeads lists the live Repos named by id or display name, with
// each one's lead Agent.
func ReposNamedWithLeads(q Queryer, name string) ([]RepoLeadRef, error) {
	rows, err := q.Query(`SELECT id,`+RepoTopAgentOfSQL("repos.id")+` FROM repos WHERE (id=? OR display_name=? COLLATE NOCASE) AND archived=0`, name, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RepoLeadRef
	for rows.Next() {
		var r RepoLeadRef
		if err := rows.Scan(&r.ID, &r.Lead); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// AgentRole is an Agent's ID and role.
type AgentRole struct{ ID, Role string }

// LiveAgents lists the Agents that are not tombstoned.
func LiveAgents(q Queryer) ([]AgentRole, error) {
	rows, err := q.Query(`SELECT id, role FROM agents WHERE tombstone=0 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentRole
	for rows.Next() {
		var a AgentRole
		if err := rows.Scan(&a.ID, &a.Role); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// RepoLeadRow is a Repo, its lead Agent and whether it is archived.
type RepoLeadRow struct {
	ID, Lead string
	Archived bool
}

// RepoLeads lists every Repo with its lead Agent and archive state.
func RepoLeads(q Queryer) ([]RepoLeadRow, error) {
	rows, err := q.Query(`SELECT id, COALESCE(lead_agent_id,''), archived FROM repos ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RepoLeadRow
	for rows.Next() {
		var r RepoLeadRow
		var archived int64
		if err := rows.Scan(&r.ID, &r.Lead, &archived); err != nil {
			return nil, err
		}
		r.Archived = archived != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// MergerRepos reads the Repo in which each merger Agent's session runs.
func MergerRepos(q Queryer) (map[string]string, error) {
	return Pairs(q, `SELECT s.agent_id, MIN(r.id) FROM repos r JOIN sessions s ON s.id=r.merger_session WHERE s.agent_id IS NOT NULL GROUP BY s.agent_id`)
}

// MergeScopes reads the Repo each Agent holds a merge scope over.
func MergeScopes(q Queryer) (map[string]string, error) {
	return Pairs(q, `SELECT node, MIN(SUBSTR(over_ref,6)) FROM node_scopes WHERE kind='merge' AND over_ref LIKE 'repo:%' GROUP BY node`)
}

// AgentRepo is an Agent and the Repo one of its sessions works in.
type AgentRepo struct{ Agent, Repo string }

// SessionWorkRepos lists the lasting sessions' Agents and Repos, most recently
// active in use first.
func SessionWorkRepos(q Queryer) ([]AgentRepo, error) {
	rows, err := q.Query(`SELECT s.agent_id, s.repo_id FROM sessions s
		WHERE s.worker='' AND s.archived_at=0 AND s.agent_id IS NOT NULL AND s.agent_id<>'' AND s.repo_id IS NOT NULL AND s.repo_id<>''
		ORDER BY s.online DESC, s.last_active DESC, s.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentRepo
	for rows.Next() {
		var a AgentRepo
		if err := rows.Scan(&a.Agent, &a.Repo); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// AgentLead is one Agent's live lead pin as the graph draws it.
type AgentLead struct {
	ID        string
	Session   sql.NullString
	Name      string
	Online    int64
	StartedBy string
}

// AgentLeadSessions lists the lead sessions the graph draws on its Agents.
func AgentLeadSessions(q Queryer) ([]AgentLead, error) {
	rows, err := q.Query(`SELECT a.id, a.lead_session, ` + OrgSessionNameSQL + `, COALESCE(x.online,0), COALESCE(x.started_by,'')
		FROM agents a
		LEFT JOIN sessions x ON x.id=a.lead_session
		WHERE a.tombstone=0 AND a.lead_session IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentLead
	for rows.Next() {
		var a AgentLead
		if err := rows.Scan(&a.ID, &a.Session, &a.Name, &a.Online, &a.StartedBy); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// OnlineSessionStarters reads who started each online session of an Agent.
func OnlineSessionStarters(q Queryer) (map[string]string, error) {
	return Pairs(q, `SELECT id, started_by FROM sessions WHERE online=1 AND agent_id IS NOT NULL`)
}

// SessionAgentAndName reads the Agent and display name of one session.
func SessionAgentAndName(q RowQueryer, session string) (agent, name string, err error) {
	err = q.QueryRow(`SELECT COALESCE(x.agent_id,''), `+OrgSessionNameSQL+` FROM sessions x WHERE x.id=?`, session).Scan(&agent, &name)
	return agent, name, err
}

// ScopeHolder is a scope one Agent holds over another node.
type ScopeHolder struct{ Node, Kind string }

// ScopesOver lists the scopes another Agent holds over the session's Agent, its
// Repo, or all.
func ScopesOver(q Queryer, agent, repo string) ([]ScopeHolder, error) {
	rows, err := q.Query(`SELECT ns.node, ns.kind FROM node_scopes ns WHERE ns.node<>?1 AND (ns.over_ref='all'
		OR ns.over_ref='agent:'||?1 OR ns.over_ref='repo:'||?2)
		ORDER BY ns.node, ns.kind`, agent, repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScopeHolder
	for rows.Next() {
		var s ScopeHolder
		if err := rows.Scan(&s.Node, &s.Kind); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// StandDown marks a session stood down for why, with the session that took
// over its work, or none.
func StandDown(q Execer, session, why, successor string) error {
	_, err := q.Exec(`UPDATE sessions SET stood_down=?, stood_down_for=? WHERE id=? AND stood_down='' AND worker=''`, why, successor, session)
	return err
}

// ClearStoodDown ends the stood-down mark of a session that works again.
func ClearStoodDown(q Execer, session string) error {
	_, err := q.Exec(`UPDATE sessions SET stood_down='', stood_down_for='' WHERE id=? AND stood_down<>''`, session)
	return err
}

// LeadPins reads the live lead session of each Agent that has one.
func LeadPins(q Queryer) (map[string]string, error) {
	return Pairs(q, `SELECT a.id, a.lead_session FROM agents a JOIN sessions s ON s.id=a.lead_session
		WHERE a.tombstone=0 AND s.archived_at=0 AND s.replaced_by=''`)
}

// LiveRepoLeads reads the lead Agent of each live Repo.
func LiveRepoLeads(q Queryer) (map[string]string, error) {
	return Pairs(q, `SELECT r.id, COALESCE(r.lead_agent_id,'') FROM repos r WHERE r.archived=0`)
}

// CTOSession reads the stored CTO session while it is live.
func CTOSession(q RowQueryer) (string, error) {
	var cto string
	err := q.QueryRow(`SELECT COALESCE((SELECT s.id FROM gateway_state st JOIN sessions s ON s.id=st.value
		WHERE st.key='cto_session' AND s.archived_at=0 AND s.replaced_by=''),'')`).Scan(&cto)
	return cto, err
}

// OnlineAgentIDs lists the Agents with an online, unarchived session.
func OnlineAgentIDs(q Queryer) (map[string]bool, error) {
	rows, err := q.Query(`SELECT DISTINCT agent_id FROM sessions WHERE online=1 AND archived_at=0 AND replaced_by='' AND agent_id<>''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var agent string
		if err := rows.Scan(&agent); err != nil {
			return nil, err
		}
		out[agent] = true
	}
	return out, rows.Err()
}

// DrawnLeads gives each of agents with no online session and no pin its most
// recently active candidate session.
func DrawnLeads(q Queryer, agents []string) (map[string]string, error) {
	if len(agents) == 0 {
		return map[string]string{}, nil
	}
	args := make([]any, len(agents))
	for i, a := range agents {
		args[i] = a
	}
	rows, err := q.Query(`SELECT s.agent_id, s.id FROM sessions s WHERE s.agent_id IN (?`+placeholders(len(args)-1)+`)
		AND `+LeadCandidateOfSQL("s.agent_id")+`
		ORDER BY MAX(s.last_active, s.last_seen) DESC, s.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var agent, session string
		if err := rows.Scan(&agent, &session); err != nil {
			return nil, err
		}
		if out[agent] == "" {
			out[agent] = session
		}
	}
	return out, rows.Err()
}

// placeholders returns n copies of ",?" for an IN list already holding one.
func placeholders(n int) string {
	s := ""
	for i := 0; i < n; i++ {
		s += ",?"
	}
	return s
}

// CallerSession is a session that started a worker, as the placement rule
// reads it.
type CallerSession struct{ ID, Agent, Repo, Harness, Worker string }

// CallerSessions reads the sessions whose ids the caller names.
func CallerSessions(q Queryer, ids []string) ([]CallerSession, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := q.Query(`SELECT id,COALESCE(agent_id,''),COALESCE(repo_id,''),harness,
		COALESCE(CASE WHEN json_valid(worker) THEN json_extract(worker,'$.owner') END,'')
		FROM sessions WHERE id IN (?`+placeholders(len(args)-1)+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CallerSession
	for rows.Next() {
		var c CallerSession
		if err := rows.Scan(&c.ID, &c.Agent, &c.Repo, &c.Harness, &c.Worker); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// PlaceRow is one session as the session placement rule reads it.
type PlaceRow struct {
	Agent, Repo, Harness, Name string
	IsWorker                   bool
	Worker                     string
	Online, Archived, Replaced bool
	NoNode, Merger             bool
	RepoName, RepoLeadAgent    string
	RepoArchived               bool
	CTO                        string
	CTOGone                    bool
	Pin, RepoPin               string
}

// PlaceRowOf reads one session and both lead pins the placement rule may need,
// by primary key only. It returns sql.ErrNoRows for an unknown session.
func PlaceRowOf(q RowQueryer, session string) (PlaceRow, error) {
	var i PlaceRow
	var worker string
	err := q.QueryRow(`SELECT COALESCE(s.agent_id,''), COALESCE(s.repo_id,''), s.harness, COALESCE(NULLIF(s.name,''),s.id),
		s.worker<>'', COALESCE(CASE WHEN json_valid(s.worker) THEN json_extract(s.worker,'$.owner') END,''),
		s.online<>0, s.archived_at<>0, s.replaced_by<>'', n.id IS NULL, (COALESCE(a.role,'')='merger' OR EXISTS(SELECT 1 FROM repos m WHERE m.merger_session=s.id AND m.merger_session<>'')),
		COALESCE(NULLIF(r.display_name,''),s.repo_id,''), COALESCE(CASE WHEN r.archived=0 THEN r.lead_agent_id END,''), COALESCE(r.archived,0)<>0,
		COALESCE(ct.value,''), c.id IS NULL, COALESCE(p.id,''), COALESCE(rp.id,'')
		FROM sessions s
		LEFT JOIN nodes n ON n.id=s.node_id
		LEFT JOIN agents a ON a.id=s.agent_id
		LEFT JOIN sessions p ON p.id=a.lead_session AND a.tombstone=0 AND p.archived_at=0 AND p.replaced_by=''
		LEFT JOIN repos r ON r.id=s.repo_id
		LEFT JOIN agents ra ON ra.id=r.lead_agent_id AND r.archived=0 AND ra.tombstone=0
		LEFT JOIN sessions rp ON rp.id=ra.lead_session AND rp.archived_at=0 AND rp.replaced_by=''
		LEFT JOIN gateway_state ct ON ct.key='cto_session'
		LEFT JOIN sessions c ON c.id=ct.value AND c.archived_at=0 AND c.replaced_by=''
		WHERE s.id=?`, session).
		Scan(&i.Agent, &i.Repo, &i.Harness, &i.Name,
			&i.IsWorker, &worker, &i.Online, &i.Archived, &i.Replaced, &i.NoNode, &i.Merger,
			&i.RepoName, &i.RepoLeadAgent, &i.RepoArchived, &i.CTO, &i.CTOGone, &i.Pin, &i.RepoPin)
	i.Worker = worker
	return i, err
}

// DrawnLead reads the session the placement rule draws for one Agent with no
// lead pin.
func DrawnLead(q RowQueryer, agent string) (string, error) {
	return Value(q, DrawnLeadSQL, agent)
}

// GraphNode is one row of the node read: a name, its kind and where it came
// from.
type GraphNode struct {
	Name, Kind        string
	CreatedAt         int64
	Root              string
	Explicit, Checked int64
	Rank              int64
}

// explicitNodesSQL lists the repos that have a charter value.
const explicitNodesSQL = `SELECT c.scope AS name,'component' AS kind,COALESCE(r.created_at,0) AS created_at,1 AS rank FROM (SELECT DISTINCT scope FROM charter_values WHERE level='repo') c LEFT JOIN repos r ON r.id=c.scope`

// chartedSQL lists the repos that have a charter value.
const chartedSQL = `SELECT scope FROM charter_values WHERE level='repo'`

// GraphNodes reads explicit and implicit nodes, ordered by name.
func GraphNodes(q Queryer) ([]GraphNode, error) {
	rows, err := q.Query(`SELECT name,kind,created_at,1,'',2,rank FROM (` + explicitNodesSQL + `)
 UNION ALL SELECT name,'component',0,0,path,graph_excluded,2 FROM projects WHERE graph_excluded<>1
 UNION ALL SELECT DISTINCT repo_project,'component',0,0,repo_root,graph_excluded,2 FROM sessions WHERE archived_at=0 AND graph_excluded<>1 AND repo_project<>'' AND repo_project NOT IN (` + chartedSQL + `)
 UNION ALL SELECT source,'component',0,1,'',2,2 FROM graph_edges WHERE kind<>'reports_to' AND source<>'*' AND source NOT LIKE '/delivery/%'
 UNION ALL SELECT target,'component',0,1,'',2,2 FROM graph_edges WHERE kind<>'reports_to' ORDER BY 1,7`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GraphNode
	for rows.Next() {
		var n GraphNode
		if err := rows.Scan(&n.Name, &n.Kind, &n.CreatedAt, &n.Explicit, &n.Root, &n.Checked, &n.Rank); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// StepTasksOfStep selects the unclaimed tasks of one delivery step in one
// project, as the delivery step-owner write hands them to endStepTasks.
const StepTasksOfStep = `t.claimed_by='' AND t.step=? AND t.for_step=? AND t.after_merge=? AND t.change_id IN (SELECT id FROM delivery_changes WHERE project=?)`

// AgentOption is an agent a session may be given.
type AgentOption struct{ ID, DisplayName, Role string }

// AssignableAgents lists the agents a session may be given, by display name. The
// CTO and the bot apps are never given to a session, and a tombstoned agent is
// gone.
func AssignableAgents(q Queryer) ([]AgentOption, error) {
	rows, err := q.Query(`SELECT id,display_name,role FROM agents WHERE tombstone=0 AND role NOT IN ('cto','bot') ORDER BY display_name,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentOption
	for rows.Next() {
		var a AgentOption
		if err := rows.Scan(&a.ID, &a.DisplayName, &a.Role); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// AgentIsLive says whether an agent with id exists and is not tombstoned.
func AgentIsLive(q RowQueryer, id string) (bool, error) {
	var live bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM agents WHERE id=? AND tombstone=0)`, id).Scan(&live)
	return live, err
}

// RepoLeadDisplayName is the name of the lead Agent of a repo: its display name,
// else its ID, else "unassigned Agent". It returns sql.ErrNoRows for an unknown
// repo.
func RepoLeadDisplayName(q RowQueryer, repo string) (string, error) {
	var name string
	err := q.QueryRow(`SELECT COALESCE(a.display_name,r.lead_agent_id,'unassigned Agent') FROM repos r LEFT JOIN agents a ON a.id=r.lead_agent_id WHERE r.id=?`, repo).Scan(&name)
	return name, err
}

// RegisteredMergers counts the repos that have a merger session.
func RegisteredMergers(q RowQueryer) (int, error) {
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM repos WHERE merger_session<>''`).Scan(&n)
	return n, err
}

// RunsMerger says whether session is the merger of some repo.
func RunsMerger(q RowQueryer, session string) (bool, error) {
	var merger bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM repos WHERE merger_session=?)`, session).Scan(&merger)
	return merger, err
}

// LeadSeatHeld says whether session holds the lead seat of some Agent.
func LeadSeatHeld(q RowQueryer, session string) (bool, error) {
	var seat bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM agents WHERE lead_session=?)`, session).Scan(&seat)
	return seat, err
}
