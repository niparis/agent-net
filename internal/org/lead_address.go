package org

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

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
// This prevents stale or forged addresses from selecting a different session.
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
