package sessions

import (
	"database/sql"
	"errors"
	"strings"

	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	"github.com/niparis/agent-net/internal/protocol"
)

// CheckActiveSessionIdentity runs in the same transaction as identity writes.
// It tests the session against the Graph gate and the rows it names.
func CheckActiveSessionIdentity(q RowQueryer, session string) error {
	inactive, err := dbsessions.On(q).InactiveIdentity(stmtCtx, session)
	if err != nil {
		return err
	}
	if inactive {
		return reject("session identity is inactive")
	}
	return nil
}

// SessionAgentOwner checks an authenticated machine's owner pseudo-session.
func SessionAgentOwner(q RowQueryer, node, owner string) error {
	return requireOwner(q, node, owner, "only this machine's owner may change session agents")
}

// requireOwner refuses unless owner is the owner pseudo-session of the node.
func requireOwner(q RowQueryer, node, owner, refusal string) error {
	allowed, err := dbsessions.On(q).IsMachineOwner(stmtCtx, dbsessions.IsMachineOwnerParams{ID: owner, NodeID: node})
	if err != nil {
		return err
	}
	if !allowed {
		return reject("%s", refusal)
	}
	return nil
}

// SessionAgentOptions lists the agents a session may be given.
func (s *Store) SessionAgentOptions(node, owner string) (protocol.SessionAgentOptions, error) {
	out := protocol.SessionAgentOptions{Agents: []protocol.SessionAgentOption{}}
	if err := SessionAgentOwner(s.db, node, owner); err != nil {
		return out, err
	}
	rows, err := s.db.Query(`SELECT id,display_name,role FROM agents WHERE tombstone=0 AND role NOT IN ('cto','bot') ORDER BY display_name,id`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var a protocol.SessionAgentOption
		if err := rows.Scan(&a.ID, &a.Name, &a.Role); err != nil {
			return out, err
		}
		out.Agents = append(out.Agents, a)
	}
	return out, rows.Err()
}

// SetSessionAgent gives a lasting session another agent.
func (s *Store) SetSessionAgent(node string, p protocol.SessionAgentSetRequest) (protocol.SessionAgentSetResult, error) {
	res := protocol.SessionAgentSetResult{OK: true}
	p.Agent = strings.TrimSpace(p.Agent)
	if p.SessionID == "" || p.Agent == "" {
		return res, reject("session and agent are required")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return res, err
	}
	defer tx.Rollback()
	if err := SessionAgentOwner(tx, node, p.Owner); err != nil {
		return res, err
	}
	state, err := dbsessions.On(tx).AgentChangeState(stmtCtx, p.SessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return res, reject("unknown session %q", p.SessionID)
	}
	if err != nil {
		return res, err
	}
	old := state.AgentID
	if protocol.IsOwner(state.Harness) || state.Harness == "cto" || state.Harness == "bot" || state.Worker != "" {
		return res, reject("only a lasting agent session can change its agent")
	}
	if state.Online == 0 {
		return res, reject("session is offline")
	}
	var exists bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM agents WHERE id=? AND tombstone=0 AND role NOT IN ('cto','bot'))`, p.Agent).Scan(&exists); err != nil {
		return res, err
	}
	if !exists {
		return res, reject("unknown or unavailable agent")
	}
	if old == p.Agent {
		return res, tx.Commit()
	}
	if err = dbsessions.On(tx).SetSessionAgent(stmtCtx, dbsessions.SetSessionAgentParams{AgentID: sql.NullString{String: p.Agent, Valid: true}, ID: p.SessionID}); err != nil {
		return res, err
	}
	// The new Agent and the one the session left both keep I1: a lead that
	// changes Agent hands its lead to a live session of the old one.
	if err = s.keepLeadTx(tx, p.Agent); err != nil {
		return res, err
	}
	if err = s.keepLeadTx(tx, old); err != nil {
		return res, err
	}
	if err = CheckActiveSessionIdentity(tx, p.SessionID); err != nil {
		return res, err
	}
	return res, tx.Commit()
}
