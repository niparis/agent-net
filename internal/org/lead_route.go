package org

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// routeLead runs in the message transaction after the original reply has been
// authorized. The normal request gate then checks the actual recipient.
// RouteLead runs in the message transaction after the original reply has been
// authorized. The normal request gate then checks the actual recipient.
func (s *Store) RouteLead(tx *sql.Tx, m *protocol.Message, now time.Time, quota LeadQuotaReader) (string, error) {
	return RouteLeadWith(tx, m, now, quota, s.deps.BusyForText)
}

func RouteLeadWith(tx *sql.Tx, m *protocol.Message, now time.Time, quota LeadQuotaReader, busy func(Querier, string, time.Time) (string, error)) (string, error) {
	if busy == nil {
		busy = func(Querier, string, time.Time) (string, error) { return "", nil }
	}
	if m.Type != protocol.TypeRequest {
		return "", nil
	}
	var senderRepo, harness, owner, cto string
	err := tx.QueryRow(`SELECT COALESCE(repo_id,''),harness,COALESCE(CASE WHEN json_valid(worker) THEN json_extract(worker,'$.owner') END,''),
		COALESCE((SELECT value FROM gateway_state WHERE key='cto_session'),'')
		FROM sessions WHERE id=?`, m.From).Scan(&senderRepo, &harness, &owner, &cto)
	if err != nil {
		return "", err
	}
	// The owner and the CTO talk to the session they name.
	if protocol.IsOwner(harness) || m.From == cto || m.FromCTO {
		return "", nil
	}
	// A reply always reaches the session that sent the message it answers.
	// Lead routing only applies to new requests.
	if m.ParentID != "" {
		var parentSender string
		if err = tx.QueryRow(`SELECT sender FROM messages WHERE id=?`, m.ParentID).Scan(&parentSender); err != nil && err != sql.ErrNoRows {
			return "", err
		}
		if parentSender == m.To {
			return "", nil
		}
	}
	if m.ConversationID != "" {
		var inThread bool
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE conversation_id=? AND sender=?)`, m.ConversationID, m.To).Scan(&inThread); err != nil {
			return "", err
		}
		if inThread {
			return "", nil
		}
	}
	if owner == m.To {
		return "", nil
	}
	// A worker answers to its caller, so it has no Repo lead to redirect to; a
	// session of an archived Repo has none either. A merger runs as its own Agent (decision 0160) and
	// keeps what is addressed to it. Those are delivered with no note.
	to, ok, err := SessionLeadInfoQ(tx, m.To)
	if err == nil && !ok {
		err = sql.ErrNoRows
	}
	if err != nil || to.Agent == "" || to.IsWorker || to.RepoArchived || to.Merger {
		return "", err
	}
	// The recipient's lead is its parent in the Sessions tree (decision 0205).
	// A session whose lead is the CTO, or none, leads itself: nothing is
	// redirected.
	repo, targetName := to.Repo, to.Name
	var repoLead string
	if to.Lead != "" && to.Lead != cto {
		repoLead = to.RepoLeadAgent
	}
	try := func(lead, scope, inRepo string) (string, bool, error) {
		if lead == "" {
			return "", false, nil
		}
		if same, err := IsLeadSessionQ(tx, lead, m.To); err != nil {
			return "", false, err
		} else if same {
			return "", false, nil
		}
		// The lead's own lead is inside the chain of command, so its request
		// to a member stays with that member.
		if above, err := LeadsTheLeadQ(tx, m.From, lead); err != nil {
			return "", false, err
		} else if above {
			return "", true, nil
		}
		pick, ready, err := RedirectLeadSessionQ(tx, lead, inRepo, now, quota)
		if err != nil {
			return "", false, err
		}
		if !ready {
			if pick.NoQuota {
				return LeadNoQuotaNote(pick.ResetsAt), true, nil
			}
			if pick.Fallback {
				return "Lead is waiting for its user; delivered as addressed.", true, nil
			}
			if pick.NoLead {
				return "Lead has no lead session; delivered as addressed.", true, nil
			}
			return "Lead has no live session; delivered as addressed.", true, nil
		}
		if pick.ID == m.From || pick.ID == m.To {
			return "", true, nil
		}
		where := scope
		busyText, err := busy(tx, pick.ID, now)
		if err != nil {
			return "", true, err
		}
		if busyText != "" {
			where += ", busy " + busyText
		}
		note := fmt.Sprintf("Redirected to %s (lead of %s); originally sent to %s.", pick.Name, where, targetName)
		// The sender's receipt keeps the short note. The lead's copy also says
		// what to do with the request. A fallback session is not the pinned
		// lead, so it is not told that it leads the scope.
		line := fmt.Sprintf("You lead %s: answer this, or forward it with agent_message_send.", scope)
		if pick.Fallback {
			line = "The lead session is waiting for its user. Answer this, or forward it with agent_message_send."
		}
		m.To = pick.ID
		m.Body = note + "\n" + line + "\n" + m.Body
		return note, true, nil
	}
	if repo != "" && senderRepo != repo && repoLead != "" {
		note, done, e := try(repoLead, to.RepoName, repo)
		if done || e != nil {
			return note, e
		}
	}
	if repo != "" && senderRepo != repo && repoLead == "" {
		// No lead session sits above the recipient in its Repo.
		if to.RepoLeadAgent == "" {
			return "No lead is set; delivered as addressed.", nil
		}
		if lead, err := IsLeadSessionQ(tx, to.RepoLeadAgent, m.To); err != nil || lead {
			return "", err
		}
		return "Lead has no lead session; delivered as addressed.", nil
	}
	return "", nil
}

// ResolveSessionName resolves an exact session name to the session that gets a
// message: a live session with that name first, as before, otherwise the newest
// non-archived, non-worker session of the same Agent. That session waits in the
// queue and the wake on message resumes it, like a send to its ID.
func (s *Store) ResolveSessionName(name string) (string, error) {
	rows, err := s.db.Query(`SELECT s.id,COALESCE(s.agent_id,''),s.online,s.worker,s.harness,COALESCE(n.hostname,'-'),s.cwd
		FROM sessions s LEFT JOIN nodes n ON n.id=s.node_id
		WHERE s.name=? AND s.archived_at=0 AND s.replaced_by=''`, name)
	if err != nil {
		return "", err
	}
	type liveSession struct{ id, harness, host, cwd string }
	var live []liveSession
	agents := map[string]bool{}
	for rows.Next() {
		var id, agent, worker, harness, host, cwd string
		var online int
		if err := rows.Scan(&id, &agent, &online, &worker, &harness, &host, &cwd); err != nil {
			rows.Close()
			return "", err
		}
		if harness == "owner" {
			continue
		}
		if online != 0 {
			live = append(live, liveSession{id, harness, host, cwd})
			continue
		}
		if worker == "" && agent != "" && harness != "cto" {
			agents[agent] = true
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return "", err
	}
	switch {
	case len(live) == 1:
		return live[0].id, nil
	case len(live) > 1:
		lines := make([]string, 0, len(live))
		for _, s := range live {
			lines = append(lines, fmt.Sprintf("%s (%s on %s, %s)", s.id, s.harness, s.host, s.cwd))
		}
		return "", reject("%d sessions are named %q; use a session ID: %s", len(live), name, strings.Join(lines, "; "))
	}
	if len(agents) == 0 {
		return "", reject("no session is named %q; use agent_sessions_find to find a session_id", name)
	}
	if len(agents) > 1 {
		return "", reject("more than one agent is named %q; use a session ID", name)
	}
	var agent string
	for a := range agents {
		agent = a
	}
	var id string
	err = s.db.QueryRow(`SELECT s.id FROM sessions s WHERE s.agent_id=? AND s.worker='' AND s.archived_at=0 AND s.replaced_by=''
		AND s.harness NOT IN ('owner','cto') ORDER BY s.last_seen DESC,s.id LIMIT 1`, agent).Scan(&id)
	if err == sql.ErrNoRows {
		return "", reject("no session is named %q; use agent_sessions_find to find a session_id", name)
	}
	return id, err
}

// ResolveLeadAddress resolves a Repo name or ID, a role address, or an
// exact session name, to the session that gets the message. A live session comes
// first. When the lead or agent has no live session, the newest one is returned
// so the caller stores and queues the message exactly as for a session-ID send.
func (s *Store) ResolveLeadAddress(address string) (string, error) {
	kind, name, ok := strings.Cut(strings.TrimSpace(address), ":")
	name = strings.TrimSpace(name)
	if !ok {
		address = strings.TrimSpace(address)
		if address == "" {
			return "", reject("use a session ID, an exact name or repo:<name>")
		}
		// A role address is decided before any session or agent name, so a
		// session called "cto" cannot shadow the CTO (decision 0171, phase 2).
		if id, isRole, err := s.resolveRoleAddress(s.db, address); err != nil {
			return "", err
		} else if isRole {
			return id, nil
		}
		return s.ResolveSessionName(address)
	}
	if name == "" || kind != "repo" {
		return "", reject("use repo:<name>")
	}
	return LeadAddressSessionQ(s.db, name, s.now())
}

// ValidateLeadAddress checks the explicit address again in the send transaction.
// A sender cannot use a forged address to avoid ordinary lead routing.
func ValidateLeadAddress(tx *sql.Tx, address, recipient string, now time.Time) error {
	kind, name, ok := strings.Cut(address, ":")
	name = strings.TrimSpace(name)
	if !ok || name == "" || kind != "repo" {
		return reject("invalid lead address")
	}
	chosen, err := LeadAddressSessionQ(tx, name, now)
	if err != nil || chosen != recipient {
		return reject("lead for %s changed or went offline; retry the address", address)
	}
	return nil
}

// LimitedNote is the extra line in the sender's receipt when the recipient
// hit its provider usage limit. The message is still delivered.
func LimitedNote(tx *sql.Tx, recipient string, now time.Time) (string, error) {
	var until int64
	var reason, name string
	err := tx.QueryRow(`SELECT s.limited_until,s.limited_reason,COALESCE(NULLIF(s.name,''),s.id) FROM sessions s WHERE s.id=?`, recipient).Scan(&until, &reason, &name)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil || until <= now.Unix() {
		return "", err
	}
	return fmt.Sprintf("%s hit its %s; it can answer after %s UTC", name, protocol.LimitKind(reason), time.Unix(until, 0).UTC().Format("15:04")), nil
}

// LeadNoQuotaNote is the sender's receipt when the lead has no quota left and
// the request is delivered as addressed.
func LeadNoQuotaNote(resetsAt int64) string {
	if resetsAt <= 0 {
		return "Lead has no quota; delivered as addressed."
	}
	return fmt.Sprintf("Lead has no quota until %s; delivered as addressed.", time.Unix(resetsAt, 0).UTC().Format("2006-01-02 15:04 UTC"))
}

// LeadsTheLeadQ says whether session is the lead of the Agent's lead session
// (decision 0205: for a Repo's lead, that is the CTO session).
func LeadsTheLeadQ(tx *sql.Tx, session, agent string) (bool, error) {
	pinned, err := AgentLeadSessionQ(tx, agent)
	if err != nil || pinned == "" {
		return false, err
	}
	above, err := SessionLeadQ(tx, pinned)
	return above != "" && above == session, err
}
