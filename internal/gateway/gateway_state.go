package gateway

import (
	"database/sql"

	"github.com/niparis/agent-net/internal/org"
)

// graphRefGateSQL is a scalar subquery for SQL that tests the typed Graph gate:
// '1' when on. The store reads the same gate in internal/org.
const graphRefGateSQL = `(SELECT value FROM gateway_state WHERE key='graph_ref_gate')`

// stateGet returns the value of key, and false when it is not set.
func stateGet(q interface{ QueryRow(string, ...any) *sql.Row }, key string) (string, bool, error) {
	return org.StateGet(q, key)
}

// stateSet writes key. updatedAt is a Unix nanosecond stamp.
func stateSet(q interface {
	Exec(string, ...any) (sql.Result, error)
}, key, value string, updatedAt int64) error {
	return org.StateSet(q, key, value, updatedAt)
}

// graphRefGateOn says whether the typed Graph cutover is on. A missing row is off.
func graphRefGateOn(q interface{ QueryRow(string, ...any) *sql.Row }) (bool, error) {
	return org.GraphRefGateOn(q)
}
