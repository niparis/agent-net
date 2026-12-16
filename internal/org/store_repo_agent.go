package org

import (
	"context"
)

// RepoRecord and AgentRecord expose the additive identities without changing Graph.
type RepoRecord struct {
	ID, DisplayName      string
	OwnerAgentID         *string
	CreatedAt, UpdatedAt int64
	Archived             bool
}

type AgentRecord struct {
	ID, DisplayName, Role string
	CreatedAt, UpdatedAt  int64
	Tombstone             bool
}

// RepoAgents returns all repos and agents, including tombstones.
func (s *Store) RepoAgents() ([]RepoRecord, []AgentRecord, error) {
	repos, err := s.q().Repos(context.Background())
	if err != nil {
		return nil, nil, err
	}
	var outRepos []RepoRecord
	for _, row := range repos {
		r := RepoRecord{ID: row.ID, DisplayName: row.DisplayName, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, Archived: row.Archived}
		if row.LeadAgentID.Valid {
			lead := row.LeadAgentID.String
			r.OwnerAgentID = &lead
		}
		outRepos = append(outRepos, r)
	}
	agents, err := s.q().Agents(context.Background())
	if err != nil {
		return nil, nil, err
	}
	var outAgents []AgentRecord
	for _, row := range agents {
		outAgents = append(outAgents, AgentRecord{
			ID: row.ID, DisplayName: row.DisplayName, Role: row.Role,
			CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, Tombstone: row.Tombstone != 0,
		})
	}
	return outRepos, outAgents, nil
}
