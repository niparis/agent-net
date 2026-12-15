package org

import (
	"database/sql"
	"github.com/niparis/agent-net/internal/protocol"
)

// SetReportCharter checks the current org tree in the same transaction as the write.
func (s *Store) SetReportCharter(nodeID, session string, q protocol.CharterSetRequest) error {
	if err := s.RequireGraphRefs(); err != nil {
		return err
	}
	if q.Level != "agent" || q.Ref != nil {
		return reject("only agent charters may be changed")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var agent, worker string
	err = tx.QueryRow(`SELECT COALESCE(agent_id,''),worker FROM sessions WHERE id=? AND node_id=? AND archived_at=0`, session, nodeID).Scan(&agent, &worker)
	if err == sql.ErrNoRows {
		return reject("session does not belong to this node")
	}
	if err != nil {
		return err
	}
	if agent == "" || worker != "" {
		return reject("an agent session is required")
	}
	parents, err := AgentParentsQ(tx)
	if err != nil {
		return err
	}
	if parents[q.Node] != agent {
		return reject("only the direct lead may change this charter")
	}
	if !protocol.CharterAttributeAtLevel("agent", q.Attr) {
		return reject("attribute is not allowed at agent level")
	}
	if err := setAgentCharterIn(tx, charterValuesLayout, q.Node, q.Attr, q.Value, session, s.now().UnixNano(), true); err != nil {
		return err
	}
	return s.charterWrote(tx.Commit())
}
