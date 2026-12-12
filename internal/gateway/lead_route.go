package gateway

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// routeLead runs in the message transaction after the original reply has been
// authorized. The normal request gate then checks the actual recipient.
func routeLead(tx *sql.Tx, m *protocol.Message, now time.Time, quota leadQuotaReader) (string, error) {
	var senderRepo, senderAgent, harness, worker, cto, chief string
	err := tx.QueryRow(`SELECT COALESCE(repo_id,''),COALESCE(agent_id,''),harness,worker,
		COALESCE((SELECT value FROM gateway_state WHERE key='cto_session'),''),
		COALESCE((SELECT value FROM gateway_state WHERE key=?),'')
		FROM sessions WHERE id=?`, chiefSessionKey, m.From).Scan(&senderRepo, &senderAgent, &harness, &worker, &cto, &chief)
	if err != nil {
		return "", err
	}
	// The owner, the CTO and the chief of staff talk to the session they name.
	if protocol.IsOwner(harness) || m.From == cto || m.FromCTO || m.From == chief {
		return "", nil
	}
	// A reply always reaches the session that sent the message it answers.
	// Lead routing only applies to new requests and notifications.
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
	if worker != "" {
		var owner string
		if err = tx.QueryRow(`SELECT COALESCE(CASE WHEN json_valid(worker) THEN json_extract(worker,'$.owner') END,'') FROM sessions WHERE id=?`, m.From).Scan(&owner); err != nil {
			return "", err
		}
		if owner == m.To {
			return "", nil
		}
	}
	// A worker answers to its caller and the chief of staff to the owner, so
	// neither has a Repo lead to redirect to; a session of an archived Repo
	// has none either. Those are delivered as addressed, with no note.
	var repo, agent, targetName string
	var skip bool
	err = tx.QueryRow(`SELECT COALESCE(s.repo_id,''),COALESCE(s.agent_id,''),COALESCE(NULLIF(s.name,''),s.id),
		s.worker<>'' OR s.id=COALESCE((SELECT value FROM gateway_state WHERE key=?),'')
		OR EXISTS(SELECT 1 FROM repos r WHERE r.id=s.repo_id AND r.archived<>0)
		FROM sessions s WHERE s.id=?`, chiefSessionKey, m.To).Scan(&repo, &agent, &targetName, &skip)
	if err != nil {
		return "", err
	}
	if agent == "" || skip {
		return "", nil
	}
	// A merger runs as its own Agent (decision 0160). A message addressed to
	// it stays with it, as when it ran as the Repo's Agent.
	if merger, err := sessionIsMergerQ(tx, m.To); err != nil || merger {
		return "", err
	}
	// The recipient's lead is its parent in the Sessions tree (decision
	// 0205), the answer every other reader uses. A session whose lead is the
	// CTO, or none, leads itself: nothing is redirected.
	treeLead, err := sessionLeadQ(tx, m.To)
	if err != nil {
		return "", err
	}
	var repoLead, repoName string
	if treeLead != "" && treeLead != cto {
		// The lead Agent is the one that pins the lead session, even when
		// the session itself now runs as another Agent.
		if err = tx.QueryRow(`SELECT COALESCE((SELECT id FROM agents WHERE lead_session=? AND tombstone=0 ORDER BY id LIMIT 1),
			(SELECT COALESCE(agent_id,'') FROM sessions WHERE id=?))`, treeLead, treeLead).Scan(&repoLead); err != nil {
			return "", err
		}
	}
	if repoLead != "" && repo != "" {
		if repoName, err = repoNameQ(tx, repo); err != nil {
			return "", err
		}
	}
	try := func(lead, scope, inRepo string) (string, bool, error) {
		if lead == "" {
			return "", false, nil
		}
		if same, err := isLeadSessionQ(tx, lead, agent, m.To); err != nil {
			return "", false, err
		} else if same {
			return "", false, nil
		}
		// The lead's own lead is inside the chain of command, so its request
		// to a member stays with that member.
		if above, err := leadsTheLeadQ(tx, m.From, lead); err != nil {
			return "", false, err
		} else if above {
			return "", true, nil
		}
		pick, ready, err := redirectLeadSessionQ(tx, lead, inRepo, now, quota)
		if err != nil {
			return "", false, err
		}
		if !ready {
			if pick.noQuota {
				return leadNoQuotaNote(pick.resetsAt), true, nil
			}
			if pick.fallback {
				return "Lead is waiting for its user; delivered as addressed.", true, nil
			}
			if pick.noLead {
				return "Lead has no lead session; delivered as addressed.", true, nil
			}
			return "Lead has no live session; delivered as addressed.", true, nil
		}
		if pick.id == m.From || pick.id == m.To {
			return "", true, nil
		}
		where := scope
		busy, err := busyForText(tx, pick.id, now)
		if err != nil {
			return "", true, err
		}
		if busy != "" {
			where += ", busy " + busy
		}
		note := fmt.Sprintf("Redirected to %s (lead of %s); originally sent to %s.", pick.name, where, targetName)
		// The sender's receipt keeps the short note. The lead's copy also says
		// what to do with the request. A fallback session is not the pinned
		// lead, so it is not told that it leads the scope.
		line := fmt.Sprintf("You lead %s: answer this or hand it off to %s with agent_message_handoff.", scope, targetName)
		if pick.fallback {
			line = fmt.Sprintf("The lead session is waiting for its user. Answer this or hand it off to %s with agent_message_handoff.", targetName)
		}
		m.To = pick.id
		m.Body = note + "\n" + line + "\n" + m.Body
		return note, true, nil
	}
	if repo != "" && senderRepo != repo && repoLead != "" {
		note, done, e := try(repoLead, repoName, repo)
		if done || e != nil {
			return note, e
		}
	}
	if repo != "" && senderRepo != repo && repoLead == "" {
		// No lead session sits above the recipient in its Repo.
		top, err := repoTopAgentQ(tx, repo)
		if err != nil {
			return "", err
		}
		if top == "" {
			return "No lead is set; delivered as addressed.", nil
		}
		if lead, err := isLeadSessionQ(tx, top, agent, m.To); err != nil || lead {
			return "", err
		}
		return "Lead has no lead session; delivered as addressed.", nil
	}
	return "", nil
}

// resolveSessionName resolves an exact session name to the session that gets a
// message: a live session with that name first, as before, otherwise the newest
// non-archived, non-worker session of the same Agent. That session waits in the
// queue and the wake on message resumes it, like a send to its ID.
func (s *Store) resolveSessionName(name string) (string, error) {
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

// ResolveLeadAddress resolves a Repo or Team name or ID, a role address, or an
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
		// session called "chief" cannot shadow the pinned chief (decision
		// 0171, phase 2).
		if id, isRole, err := resolveRoleAddress(s.db, address); err != nil {
			return "", err
		} else if isRole {
			return id, nil
		}
		return s.resolveSessionName(address)
	}
	if kind == "team" {
		return "", reject(teamAddressRefusal)
	}
	if name == "" || kind != "repo" {
		return "", reject("use repo:<name>")
	}
	return leadAddressSessionQ(s.db, name, s.now())
}

// validateLeadAddress checks the explicit address again in the send transaction.
// A sender cannot use a forged address to avoid ordinary lead routing.
func validateLeadAddress(tx *sql.Tx, address, recipient string, now time.Time) error {
	kind, name, ok := strings.Cut(address, ":")
	name = strings.TrimSpace(name)
	if !ok || name == "" || kind != "repo" {
		return reject("invalid lead address")
	}
	chosen, err := leadAddressSessionQ(tx, name, now)
	if err != nil || chosen != recipient {
		return reject("lead for %s changed or went offline; retry the address", address)
	}
	return nil
}

// limitedNote is the extra line in the sender's receipt when the recipient
// hit its provider usage limit. The message is still delivered.
func limitedNote(tx *sql.Tx, recipient string, now time.Time) (string, error) {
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

// teamAddressRefusal answers a team: address. A Team is a label (decision
// 0205): it has no lead to send to.
const teamAddressRefusal = "a team has no lead to send to (decision 0205); send to repo:<name> for a Repo's lead, or to a session"

// leadsTheLeadQ says whether session is the lead of the Agent's lead session
// (decision 0205: for a Repo's lead, that is the CTO session).
func leadsTheLeadQ(tx *sql.Tx, session, agent string) (bool, error) {
	var pinned string
	err := tx.QueryRow(`SELECT COALESCE(lead_session,'') FROM agents WHERE id=?`, agent).Scan(&pinned)
	if errors.Is(err, sql.ErrNoRows) || pinned == "" {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	above, err := sessionLeadQ(tx, pinned)
	return above != "" && above == session, err
}
