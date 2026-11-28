package gateway

import (
	"database/sql"
	"errors"
)

const (
	// graphRefGateKey is "1" once the typed Graph cutover has committed.
	graphRefGateKey = "graph_ref_gate"
	// graphRefBackupKey names the backup taken before that cutover.
	graphRefBackupKey = "graph_ref_backup"
	// graphCutoverVersionKey is the gateway version that last started, and
	// graphCutoverUpgradedKey the time (Unix nanos) it first did.
	graphCutoverVersionKey  = "graph_cutover_version"
	graphCutoverUpgradedKey = "graph_cutover_upgraded_at"
)

// graphRefGateSQL is a scalar subquery for SQL that tests the gate: '1' when on.
const graphRefGateSQL = `(SELECT value FROM gateway_state WHERE key='` + graphRefGateKey + `')`

// stateGet returns the value of key, and false when it is not set.
func stateGet(q interface{ QueryRow(string, ...any) *sql.Row }, key string) (string, bool, error) {
	var v string
	err := q.QueryRow(`SELECT value FROM gateway_state WHERE key=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return v, err == nil, err
}

// stateSet writes key. updatedAt is a Unix nanosecond stamp.
func stateSet(q interface {
	Exec(string, ...any) (sql.Result, error)
}, key, value string, updatedAt int64) error {
	_, err := q.Exec(`INSERT INTO gateway_state(key,value,updated_at) VALUES(?,?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`, key, value, updatedAt)
	return err
}

// graphRefGateOn says whether the typed Graph cutover is on. A missing row is off.
func graphRefGateOn(q interface{ QueryRow(string, ...any) *sql.Row }) (bool, error) {
	v, _, err := stateGet(q, graphRefGateKey)
	return v == "1", err
}

// legacyNodeSettingKey is the setting_values key of a node setting that the
// node settings door does not write any more.
func legacyNodeSettingKey(setting string) string { return "node_setting." + setting }
