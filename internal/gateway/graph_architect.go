package gateway

import (
	"database/sql"
)

// graph_nodes held two things, and both live elsewhere now (decision 0179,
// docs/design/graph-nodes-fold.md):
//
//   - "this repo is explicit" is "this repo has a charter value or an edge";
//   - "this name is a legacy architect" is an agent with the role architect
//     that is not tombstoned.
//
// The architect kind stays on the wire. It is computed from agents.role.
//
// architectAgentSQL says whether the name bound to ? is a legacy architect.
const architectAgentSQL = `EXISTS(SELECT 1 FROM agents WHERE id=? AND role='architect' AND tombstone=0)`

// isArchitect reports whether name is a legacy architect.
func isArchitect(q leadDB, name string) (bool, error) {
	var architect bool
	err := q.QueryRow(`SELECT `+architectAgentSQL, name).Scan(&architect)
	return architect, err
}

// putArchitectTx makes name a legacy architect: it creates the agent, or
// revives a tombstoned one. The insert trigger of graph_nodes did this.
func putArchitectTx(tx *sql.Tx, name string, now int64) error {
	_, err := tx.Exec(`INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES(?,?,'architect',?,?,0)
 ON CONFLICT(id) DO UPDATE SET role='architect', tombstone=0, updated_at=excluded.updated_at`, name, name, now, now)
	return err
}

// dropArchitectTx removes an architect: the repos it owned have no owner, and
// its agent is tombstoned. The delete trigger of graph_nodes did this.
func dropArchitectTx(tx *sql.Tx, name string, now int64) error {
	if _, err := tx.Exec(`UPDATE repos SET lead_agent_id=NULL WHERE lead_agent_id=?`, name); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE agents SET tombstone=1, updated_at=? WHERE id=?`, now, name)
	return err
}

// explicitNodesSQL lists the explicit nodes: the architects, and the repos that
// have a charter value. A repo kept visible by an edge is not here, because the
// edge branches of the node read already list it. The columns are name, kind,
// created_at (the time of the repo, 0 when it has no repos row) and a rank. An
// architect that also has a repo charter comes twice, and the lower rank wins.
const explicitNodesSQL = `SELECT id AS name,'architect' AS kind,created_at,0 AS rank FROM agents WHERE role='architect' AND tombstone=0
 UNION ALL SELECT c.scope,'component',COALESCE(r.created_at,0),1 FROM (SELECT DISTINCT scope FROM charter_values WHERE level='repo') c LEFT JOIN repos r ON r.id=c.scope`

// chartedSQL lists the repos that have a charter value. The other branches of
// the node read leave them out with NOT IN, which is cheaper than one lookup of
// charter_values for each session row.
const chartedSQL = `SELECT scope FROM charter_values WHERE level='repo'`
