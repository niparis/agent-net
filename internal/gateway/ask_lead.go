package gateway

import (
	"database/sql"

	"github.com/niparis/agent-net/internal/protocol"
)

// askLead is the lead of a member session (decision 0205): the session it
// sits under in the Sessions tree, when that is not the CTO. A member sends
// its owner questions and the merges it cannot do to this lead.
type askLead struct {
	// name is the Repo of the member, as the texts name the scope.
	name        string
	leadAgent   string
	leadSession string
}

// askLeadOf finds the lead of a member session. ok is false for a session
// whose lead is the CTO or that has no lead, and for the owner, the CTO and
// workers (which their caller answers).
func (s *Store) askLeadOf(session string) (t askLead, ok bool, err error) {
	return askLeadIn(s.db, session)
}

// askLeadIn is askLeadOf on any reader, so a caller inside a transaction
// reads through it.
func askLeadIn(q leadDB, session string) (t askLead, ok bool, err error) {
	var agent, repo, harness, worker, cto string
	err = q.QueryRow(`SELECT COALESCE(agent_id,''),COALESCE(repo_id,''),harness,worker,COALESCE((SELECT value FROM gateway_state WHERE key='cto_session'),'') FROM sessions WHERE id=?`, session).Scan(&agent, &repo, &harness, &worker, &cto)
	if err == sql.ErrNoRows {
		return t, false, nil
	}
	if err != nil {
		return t, false, err
	}
	if worker != "" || protocol.IsOwner(harness) || harness == "cto" || session == cto {
		return t, false, nil
	}
	lead, err := sessionLeadQ(q, session)
	if err != nil || lead == "" || lead == cto || lead == session {
		return t, false, err
	}
	// The lead Agent is the one that pins the lead session, as routing reads
	// it, even when the session now runs as another Agent.
	var leadRepo string
	err = q.QueryRow(`SELECT COALESCE((SELECT id FROM agents WHERE lead_session=s.id AND tombstone=0 ORDER BY id LIMIT 1),COALESCE(s.agent_id,'')),
		COALESCE(s.repo_id,'') FROM sessions s WHERE s.id=?`, lead).Scan(&t.leadAgent, &leadRepo)
	if err == sql.ErrNoRows {
		return t, false, nil
	}
	if err != nil {
		return t, false, err
	}
	if repo == "" {
		repo = leadRepo
	}
	if t.name, err = repoNameQ(q, repo); err != nil {
		return t, false, err
	}
	t.leadSession = lead
	return t, true, nil
}

// askerLead finds the lead that gets the owner questions of a member session:
// the lead session the Sessions tree puts it under. ok is false for a session
// that asks the chief of staff.
func (s *Store) askerLead(session string) (repoName, leadAgent, leadSession string, ok bool, err error) {
	t, ok, err := s.askLeadOf(session)
	if err != nil || !ok {
		return "", "", "", false, err
	}
	return t.name, t.leadAgent, t.leadSession, true, nil
}

// leadAskSession picks the session of the lead that gets the question: a live
// one, otherwise the latest one the lead agent had. The message waits for it.
// A merger is never the lead's session.
func (s *Store) leadAskSession(leadAgent string) (id, name string, err error) {
	id, name, err = liveLeadSessionQ(s.db, leadAgent, "", s.now())
	if err != sql.ErrNoRows {
		return id, name, err
	}
	err = s.db.QueryRow(`SELECT s.id,a.display_name FROM sessions s JOIN agents a ON a.id=s.agent_id
		WHERE s.agent_id=? AND s.worker='' AND s.archived_at=0 AND s.replaced_by='' AND s.harness NOT IN ('owner','cto') AND a.role<>'merger' ORDER BY s.last_seen DESC,s.id LIMIT 1`, leadAgent).Scan(&id, &name)
	if err == sql.ErrNoRows {
		return "", "", nil
	}
	return id, name, err
}

// SessionLeadFor returns the lead of a member session. It is the read behind
// query.session_lead: the Claude Code hint hook uses it to name the lead when a
// merge or another blocked step was denied. An empty result means the session
// is not a member: its lead is the CTO, or it has none.
func (s *Store) SessionLeadFor(session string) (protocol.SessionLeadResult, error) {
	var out protocol.SessionLeadResult
	t, ok, err := s.askLeadOf(session)
	if err != nil || !ok {
		return out, err
	}
	return protocol.SessionLeadResult{Lead: sessionLabel(s.db, t.leadSession), LeadSession: t.leadSession}, nil
}
