package gateway

import (
	"database/sql"

	"github.com/niparis/agent-net/internal/org"
)

// graphRefGateSQL is a scalar subquery for SQL that tests the typed Graph gate:
// '1' when on. The store reads the same gate in internal/org.
const graphRefGateSQL = `(SELECT value FROM gateway_state WHERE key='graph_ref_gate')`

// stateSet writes key. updatedAt is a Unix nanosecond stamp.
func stateSet(q interface {
	Exec(string, ...any) (sql.Result, error)
}, key, value string, updatedAt int64) error {
	return org.StateSet(q, key, value, updatedAt)
}
