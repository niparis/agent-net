package org

import (
	"context"

	"github.com/niparis/agent-net/internal/protocol"
)

// ApplyAgentScopes puts the scopes and the pinned lead session of each
// session's Agent on the rows of one agents read (decision 0166, decision
// 0160). It is one query for every Agent in the rows, not one per row: the
// session list is the hot read, and the scopes table is small.
func (s *Store) ApplyAgentScopes(rows []protocol.AgentView) error {
	var ids []string
	seen := map[string]bool{}
	for _, a := range rows {
		if a.AgentID != "" && !seen[a.AgentID] {
			seen[a.AgentID] = true
			ids = append(ids, a.AgentID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	res, err := s.q().AgentScopeRows(context.Background(), ids)
	if err != nil {
		return err
	}
	type agentScopes struct {
		lead   string
		scopes []protocol.Scope
	}
	byAgent := map[string]*agentScopes{}
	for _, row := range res {
		sc := protocol.Scope{Kind: row.Kind, Over: row.OverRef, Note: row.Note, SetBy: row.SetBy, SetAt: row.SetAt}
		got := byAgent[row.ID]
		if got == nil {
			got = &agentScopes{lead: row.LeadSession}
			byAgent[row.ID] = got
		}
		if sc.Kind != "" {
			sc.Node = row.ID
			got.scopes = append(got.scopes, sc)
		}
	}
	for i := range rows {
		got := byAgent[rows[i].AgentID]
		if got == nil {
			continue
		}
		rows[i].AgentLeadSession = got.lead
		rows[i].Scopes = got.scopes
	}
	return nil
}
