package org

import (
	"database/sql"
	"errors"

	"github.com/niparis/agent-net/internal/protocol"
)

// The session tree is right because the writes keep it right (decision 0193,
// I1 to I3). Every write that can change who leads an Agent calls keepLeadTx
// for that Agent in its own transaction: a new session, an Agent change, a
// lead_set, a stop, an archive, a replace and a lead whose folder is gone.
// Nothing repairs the tree later, and nothing asks the CTO which session leads.

// LeadCandidateSQL is the condition, on sessions alias s, that a session may
// be the lead session of the Agent given as its one argument: a lasting
// session of that Agent, not archived or replaced, not the owner, the CTO, a
// bot or a merger.
var LeadCandidateSQL = LeadCandidateOfSQL("?")

// LeadCandidateOfSQL is LeadCandidateSQL for the Agent the SQL expression
// agent names, so the tree self-check reads the same condition in a join.
// The test that merger_session is not empty lets SQLite use the partial
// index repos_merger_session instead of scanning repos for each session.
func LeadCandidateOfSQL(agent string) string {
	return `s.agent_id=` + agent + ` AND s.worker='' AND s.archived_at=0 AND s.replaced_by=''
	AND s.harness NOT IN ('owner','cto','bot')
	AND NOT EXISTS(SELECT 1 FROM repos pm WHERE pm.merger_session=s.id AND pm.merger_session<>'')`
}

// keepLeadTx holds I1 for one Agent. An Agent that leads nothing has no lead
// session. An Agent that leads something keeps its lead session while that
// session is online and not stopped. Otherwise the lead goes to a live
// session of the Agent, in this order: the session that replaced the old
// lead, the one the owner used last, the oldest. Offline sessions never take
// the lead (I4); an offline lead with no live session to follow it stays
// the lead until it is archived or replaced, so a lead that is away does not
// leave its members without a parent. An offline lead whose folder is gone
// cannot come back, so a member Agent's session may follow it too.
func (s *Store) KeepLeadTx(q ReadWriter, agent string) error {
	if agent == "" || agent == "cto" {
		return nil
	}
	var pin string
	var gone bool
	err := q.QueryRow(`SELECT COALESCE(a.lead_session,''), COALESCE(p.folder_gone_at<>0 AND p.online=0,0)
		FROM agents a LEFT JOIN sessions p ON p.id=a.lead_session WHERE a.id=?`, agent).Scan(&pin, &gone)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	leads, err := AgentLeadsAnythingQ(q, agent)
	if err != nil {
		return err
	}
	if !leads {
		if pin == "" {
			return nil
		}
		_, err = q.Exec(`UPDATE agents SET lead_session=NULL WHERE id=?`, agent)
		return err
	}
	var next string
	err = q.QueryRow(`SELECT s.id FROM sessions s WHERE `+LeadCandidateSQL+` AND s.online=1 AND s.stood_down=''
		ORDER BY s.id=? DESC, s.id=COALESCE((SELECT replaced_by FROM sessions WHERE id=?),'') DESC,
		s.owner_used_at DESC, s.created_at, s.id LIMIT 1`, agent, pin, pin).Scan(&next)
	if errors.Is(err, sql.ErrNoRows) && gone {
		next, err = AdoptMemberSessionTx(q, agent)
	}
	if errors.Is(err, sql.ErrNoRows) {
		if pin == "" {
			return nil
		}
		var kept bool
		if err = q.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions s WHERE s.id=? AND `+LeadCandidateSQL+`)`, pin, agent).Scan(&kept); err != nil || kept {
			return err
		}
		_, err = q.Exec(`UPDATE agents SET lead_session=NULL WHERE id=?`, agent)
		return err
	}
	if err != nil || next == pin {
		return err
	}
	if err = s.SetAgentLeadSessionTx(q, agent, next); err != nil {
		return err
	}
	if gone {
		s.logf("lead.moved", "agent", agent, "from", pin, "to", next, "reason", "folder_gone")
	}
	return nil
}

// AdoptMemberSessionTx moves a live member session of a Repo the Agent leads
// into that Agent, so it can lead: the one the owner used last, else the
// oldest. It returns sql.ErrNoRows when there is none.
func AdoptMemberSessionTx(q ReadWriter, lead string) (string, error) {
	var id string
	err := q.QueryRow(`SELECT s.id FROM sessions s JOIN agents a ON a.id=s.agent_id
		WHERE s.repo_id IN (SELECT id FROM repos WHERE archived=0 AND `+repoTopAgentExpr+`=?)
		AND `+LeadCandidateOfSQL("a.id")+` AND s.online=1 AND s.stood_down=''
		AND a.tombstone=0 AND a.role NOT IN ('cto','bot','merger') AND a.id NOT IN (`+LeadingAgentsSQL+`)
		ORDER BY s.owner_used_at DESC, s.created_at, s.id LIMIT 1`, lead).Scan(&id)
	if err != nil {
		return "", err
	}
	_, err = q.Exec(`UPDATE sessions SET agent_id=? WHERE id=?`, lead, id)
	return id, err
}

// takeGoneLeadTx runs for a session that just came online: it may be the first
// one able to follow a lead whose folder is gone.
func (s *Store) TakeGoneLeadTx(q ReadWriter, session string) error {
	agents, err := AgentIDsQ(q, `SELECT a.id FROM sessions s
		JOIN agents a ON a.id=s.agent_id OR a.id=(SELECT lead_agent_id FROM repos WHERE id=s.repo_id)
		JOIN sessions p ON p.id=a.lead_session
		WHERE s.id=? AND p.folder_gone_at<>0 AND p.online=0`, session)
	if err != nil {
		return err
	}
	for _, agent := range agents {
		if err := s.KeepLeadTx(q, agent); err != nil {
			return err
		}
	}
	return nil
}

// AgentIDsQ reads a one-column list. It closes the rows before it returns, so
// the caller may write in the same transaction.
func AgentIDsQ(q ReadWriter, query string, args ...any) ([]string, error) {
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

// OfflineLeads lists the offline lead sessions of one machine, which only that
// machine can check for a folder.
func (s *Store) OfflineLeads(nodeID string) ([]protocol.OfflineLead, error) {
	rows, err := s.db.Query(`SELECT DISTINCT p.id, p.cwd, p.folder_gone_at<>0 FROM agents a JOIN sessions p ON p.id=a.lead_session
		WHERE a.id<>'cto' AND p.node_id=? AND p.online=0 AND p.cwd<>'' AND p.archived_at=0 AND p.replaced_by=''`, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []protocol.OfflineLead
	for rows.Next() {
		var l protocol.OfflineLead
		if err := rows.Scan(&l.SessionID, &l.Cwd, &l.FolderGone); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// ReportLeadFolders records what a machine found about the folders of its
// offline lead sessions, and moves the lead off each one whose folder is now
// gone (keepLeadTx), all in one transaction. Only a change acts, so a lead_set
// that names such a session is not undone by the next report. Nothing is
// archived or deleted.
func (s *Store) ReportLeadFolders(nodeID string, gone map[string]bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for session, isGone := range gone {
		at := int64(0)
		if isGone {
			at = s.now().UnixNano()
		}
		res, err := tx.Exec(`UPDATE sessions SET folder_gone_at=? WHERE id=? AND node_id=? AND online=0 AND (folder_gone_at<>0)<>?
			AND EXISTS(SELECT 1 FROM agents WHERE lead_session=sessions.id)`, at, session, nodeID, isGone)
		if err != nil {
			return err
		}
		changed, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 0 || !isGone {
			continue
		}
		agents, err := AgentIDsQ(tx, `SELECT id FROM agents WHERE lead_session=?`, session)
		if err != nil {
			return err
		}
		for _, agent := range agents {
			if err := s.KeepLeadTx(tx, agent); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// keepLeadOfSessionTx runs keepLeadTx for the Agent a session holds now.
func (s *Store) KeepLeadOfSessionTx(q ReadWriter, session string) error {
	var agent string
	err := q.QueryRow(`SELECT COALESCE(agent_id,'') FROM sessions WHERE id=?`, session).Scan(&agent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.KeepLeadTx(q, agent)
}

// LeadingAgentsSQL lists the Agents that lead something: the lead of a live
// Repo (decision 0205). Only such an Agent gets a lead session pinned, and the
// session tree (sessionParent) reads the same list.
var LeadingAgentsSQL = `SELECT agent FROM (
	SELECT ` + RepoTopAgentOfSQL("r.id") + ` AS agent FROM repos r WHERE r.archived=0)
	WHERE agent IS NOT NULL AND agent<>''`

// AgentLeadsAnythingQ says whether an Agent is in LeadingAgentsSQL.
func AgentLeadsAnythingQ(q Querier, agent string) (bool, error) {
	var leads bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM (`+LeadingAgentsSQL+`) WHERE agent=?)`, agent).Scan(&leads)
	return leads, err
}

// LeadHeldQ says whether a lead Agent has a lead session that a new session
// must not take the Agent from: pinned, of that Agent, not archived, replaced,
// stopped or without its folder. An offline lead still counts, so a session started while the
// lead is away joins as a member and does not take the lead (I2).
func LeadHeldQ(q Querier, agent, excludeSession string) (bool, error) {
	var held bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM agents a JOIN sessions s ON s.id=a.lead_session
		WHERE a.id=? AND s.id<>? AND s.agent_id=a.id AND s.archived_at=0 AND s.replaced_by='' AND s.stood_down='' AND s.folder_gone_at=0)`,
		agent, excludeSession).Scan(&held)
	return held, err
}

// memberAgentTx returns the member Agent of a Repo (I2): the one it has
// (MemberAgentQ), or else "<repo>-agent", created at once. Its sessions sit in
// the Repo, so it reports to the Repo's lead Agent.
func (s *Store) MemberAgentTx(q ReadWriter, repoID, leadAgentID string) (string, error) {
	existing, err := MemberAgentQ(q, repoID, leadAgentID)
	if err != nil || existing != "" {
		return existing, err
	}
	member := repoID + "-agent"
	now := s.now().UnixNano()
	_, err = q.Exec(`INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES(?,?,'',?,?,0)
		ON CONFLICT(id) DO UPDATE SET tombstone=0,updated_at=excluded.updated_at`, member, member, now, now)
	return member, err
}

// MemberAgentQ is the member Agent a Repo already has: the Agent named like
// the Repo, or "<repo>-agent", or another Agent already working in the Repo, as
// long as it leads nothing. Empty when it has none.
func MemberAgentQ(q Querier, repoID, leadAgentID string) (string, error) {
	isMember := `a.tombstone=0 AND a.role NOT IN ('cto','bot','merger') AND a.id<>? AND a.id NOT IN (` + LeadingAgentsSQL + `)`
	for _, cand := range []string{repoID, repoID + "-agent"} {
		var ok bool
		if err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM agents a WHERE a.id=? AND `+isMember+`)`, cand, leadAgentID).Scan(&ok); err != nil {
			return "", err
		}
		if ok {
			return cand, nil
		}
	}
	var existing string
	err := q.QueryRow(`SELECT a.id FROM agents a JOIN sessions s ON s.agent_id=a.id
		WHERE s.repo_id=? AND s.worker='' AND `+isMember+` ORDER BY a.id LIMIT 1`, repoID, leadAgentID).Scan(&existing)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return existing, err
}

// RepoLeadQ is the Repo's lead Agent and whether it already has a lead session.
func RepoLeadQ(q Querier, repoID, excludeSession string) (lead string, held bool, err error) {
	err = q.QueryRow(`SELECT COALESCE(lead_agent_id,'') FROM repos WHERE id=?`, repoID).Scan(&lead)
	if errors.Is(err, sql.ErrNoRows) || lead == "" {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	held, err = LeadHeldQ(q, lead, excludeSession)
	return lead, held, err
}

// defaultSessionAgentQ picks the Agent of a new lasting session in repoID that
// was not started for a named Agent (I2): the Repo's lead Agent while it has
// no lead session, else the Repo's member Agent.
func (s *Store) DefaultSessionAgentQ(q ReadWriter, repoID, excludeSession string) (string, error) {
	if repoID == "" {
		return "", nil
	}
	lead, held, err := RepoLeadQ(q, repoID, excludeSession)
	if err != nil || !held {
		return lead, err
	}
	return s.MemberAgentTx(q, repoID, lead)
}

// newSessionAgent is defaultSessionAgentQ for a read before the session exists:
// it writes nothing. A member Agent that is not created yet has no charter, so
// it is empty here.
func (s *Store) NewSessionAgent(repoID string) (string, error) {
	lead, held, err := RepoLeadQ(s.db, repoID, "")
	if err != nil || !held {
		return lead, err
	}
	return MemberAgentQ(s.db, repoID, lead)
}

// assignDefaultSessionAgentsQ gives the matching sessions with no Agent their
// default Agent, and keeps I1 for each Agent it hands out.
func (s *Store) AssignDefaultSessionAgentsQ(q ReadWriter, where string, args ...any) error {
	rows, err := q.Query(`SELECT id, repo_id FROM sessions WHERE worker='' AND agent_id IS NULL AND repo_id IS NOT NULL AND repo_id<>'' AND `+where, args...)
	if err != nil {
		return err
	}
	type pair struct{ id, repo string }
	var targets []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.id, &p.repo); err != nil {
			rows.Close()
			return err
		}
		targets = append(targets, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, t := range targets {
		agent, err := s.DefaultSessionAgentQ(q, t.repo, t.id)
		if err != nil {
			return err
		}
		if agent == "" {
			continue
		}
		if _, err := q.Exec(`UPDATE sessions SET agent_id=? WHERE id=? AND agent_id IS NULL`, agent, t.id); err != nil {
			return err
		}
		if err := s.KeepLeadTx(q, agent); err != nil {
			return err
		}
	}
	return nil
}

// ArchiveSubagentSession takes back a session the daemon registered for a
// conversation that the harness later named as a subagent. A subagent is never
// a main session, so it goes offline and archived, and a lead seat it took
// passes to a live session of its Agent or is left empty (I1). It runs for a
// session of the calling machine only, and asking twice changes nothing.
func (s *Store) ArchiveSubagentSession(nodeID, session string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var node, harness, worker string
	err = tx.QueryRow(`SELECT node_id,harness,worker FROM sessions WHERE id=?`, session).Scan(&node, &harness, &worker)
	if errors.Is(err, sql.ErrNoRows) {
		return reject("unknown session %s", session)
	}
	if err != nil {
		return err
	}
	if node != nodeID {
		return reject("only the machine that holds a session can archive it as a subagent")
	}
	if harness != "agy" || worker != "" {
		return reject("only an agy main conversation is archived as a subagent")
	}
	if _, err = tx.Exec(`UPDATE sessions SET online=0, harness_lost=0, archived_at=CASE WHEN archived_at=0 THEN ? ELSE archived_at END WHERE id=?`, s.now().UnixNano(), session); err != nil {
		return err
	}
	if err = s.KeepLeadOfSessionTx(tx, session); err != nil {
		return err
	}
	return tx.Commit()
}
