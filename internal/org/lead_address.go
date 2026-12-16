package org

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	dborg "github.com/niparis/agent-net/internal/db/org"
	"github.com/niparis/agent-net/internal/protocol"
)

// ResolveSessionName resolves an exact session name to the session that gets a
// message: a live session with that name first, as before, otherwise the newest
// non-archived, non-worker session of the same Agent. That session waits in the
// queue and the wake on message resumes it, like a send to its ID.
func (s *Store) ResolveSessionName(name string) (string, error) {
	rows, err := s.q().SessionsNamed(context.Background(), name)
	if err != nil {
		return "", err
	}
	type liveSession struct{ id, harness, host, cwd string }
	var live []liveSession
	agents := map[string]bool{}
	for _, row := range rows {
		if row.Harness == "owner" {
			continue
		}
		if row.Online != 0 {
			live = append(live, liveSession{row.ID, row.Harness, row.Hostname, row.Cwd})
			continue
		}
		if row.Worker == "" && row.AgentID != "" && row.Harness != "cto" {
			agents[row.AgentID] = true
		}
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
	id, err := s.q().NewestSessionOfAgent(context.Background(), agent)
	if errors.Is(err, sql.ErrNoRows) {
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
	row, err := dborg.New(tx).SessionLimit(context.Background(), recipient)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil || row.LimitedUntil <= now.Unix() {
		return "", err
	}
	return fmt.Sprintf("%s hit its %s; it can answer after %s UTC", row.Name, protocol.LimitKind(row.LimitedReason), time.Unix(row.LimitedUntil, 0).UTC().Format("15:04")), nil
}
