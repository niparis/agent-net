package org

import "github.com/niparis/agent-net/internal/protocol"

func (s *Store) RepoAgentLimit(repo string) (protocol.RepoAgentLimit, error) {
	var out protocol.RepoAgentLimit
	err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions s WHERE s.repo_id=? AND s.online=1 AND s.worker='' AND s.harness NOT IN ('owner','cto','bot') AND s.id<>COALESCE((SELECT value FROM gateway_state WHERE key='cto_session'),'') AND NOT EXISTS(SELECT 1 FROM repos m WHERE m.merger_session=s.id)`, repo).Scan(&out.AgentCount)
	return out, err
}
