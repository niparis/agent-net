package org

import (
	"context"

	"github.com/niparis/agent-net/internal/protocol"
)

func (s *Store) RepoAgentLimit(repo string) (protocol.RepoAgentLimit, error) {
	var out protocol.RepoAgentLimit
	count, err := s.q().RepoAgentCount(context.Background(), repo)
	if err != nil {
		return out, err
	}
	out.AgentCount = int(count)
	return out, nil
}
