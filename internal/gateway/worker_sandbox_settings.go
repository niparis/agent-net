package gateway

import (
	"database/sql"
	"strings"

	dbnodes "github.com/niparis/agent-net/internal/db/nodes"
)

const workerSandboxKey = "workers.sandbox_level"

// workerProjectNamesTx follows Graph's node discovery, including its filtering
// of implicit projects, without opening another connection during a migration.
func workerProjectNamesTx(tx *sql.Tx) (map[string][]string, error) {
	return workerProjectNames(tx, false)
}

func workerProjectNames(tx *sql.Tx, legacy bool) (map[string][]string, error) {
	candidates, err := dbnodes.WorkerProjectCandidates(tx, legacy)
	if err != nil {
		return nil, err
	}
	return foldWorkerProjectNames(candidates), nil
}

func workerProjectNamesCurrent(q dbnodes.Querier) (map[string][]string, error) {
	candidates, err := dbnodes.WorkerProjectCandidatesCurrent(q)
	if err != nil {
		return nil, err
	}
	return foldWorkerProjectNames(candidates), nil
}

func foldWorkerProjectNames(candidates []dbnodes.WorkerProjectCandidate) map[string][]string {
	names := map[string][]string{}
	seen := map[string]bool{}
	for _, c := range candidates {
		if !c.Explicit && (c.Root == "" || (c.GraphExcluded == 0 && !graphProjectRoot(c.Root))) {
			continue
		}
		if !seen[c.Name] {
			k := strings.ToLower(c.Name)
			names[k] = append(names[k], c.Name)
			seen[c.Name] = true
		}
	}
	return names
}
