package gateway

import (
	"database/sql"
	"strings"
)

const workerSandboxKey = "workers.sandbox_level"

// workerProjectNamesTx follows Graph's node discovery, including its filtering
// of implicit projects, without opening another connection during a migration.
func workerProjectNamesTx(tx *sql.Tx) (map[string][]string, error) {
	return workerProjectNames(tx, false)
}

func workerProjectNames(tx *sql.Tx, legacy bool) (map[string][]string, error) {
	var hasArchive bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('sessions') WHERE name='archived_at')`).Scan(&hasArchive); err != nil {
		return nil, err
	}
	filter := ""
	if hasArchive {
		filter = "archived_at=0 AND "
	}
	// The explicit nodes: the rows of graph_nodes on an old store, else the
	// architects and the repos with a charter value. A name that comes from
	// several branches is kept once by the loop below.
	explicit := `SELECT id AS name FROM agents WHERE role='architect' AND tombstone=0 UNION SELECT scope FROM charter_values WHERE level='repo'`
	if legacy {
		explicit = `SELECT name FROM graph_nodes`
	}
	rows, err := tx.Query(`SELECT name,1,'',2 FROM (` + explicit + `)
 UNION ALL SELECT name,0,path,graph_excluded FROM projects WHERE graph_excluded<>1
 UNION ALL SELECT repo_project,0,repo_root,graph_excluded FROM sessions WHERE ` + filter + `graph_excluded<>1 AND repo_project<>''
 UNION ALL SELECT source,1,'',2 FROM graph_edges WHERE source<>'*'
 UNION ALL SELECT target,1,'',2 FROM graph_edges ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := map[string][]string{}
	seen := map[string]bool{}
	for rows.Next() {
		var name, root string
		var explicit, checked int
		if err := rows.Scan(&name, &explicit, &root, &checked); err != nil {
			return nil, err
		}
		if explicit == 0 && (root == "" || (checked == 0 && !graphProjectRoot(root))) {
			continue
		}
		if !seen[name] {
			k := strings.ToLower(name)
			names[k] = append(names[k], name)
			seen[name] = true
		}
	}
	return names, rows.Err()
}
