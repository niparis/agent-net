package gateway

import (
	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	"github.com/niparis/agent-net/internal/protocol"
)

// RestoreMergerRegistrations restores registrations without changing routing
// edges or pipeline settings.
func (s *Store) RestoreMergerRegistrations(project string, saved []protocol.MergerSetRequest) error {
	if project == "" {
		return reject("project required")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range saved {
		if q.Project != project || q.NodeID == "" || q.SessionID == "" {
			return reject("invalid merger snapshot")
		}
		valid, err := dbsessions.On(tx).IsRepoSession(stmtCtx, repoSession(q.SessionID, q.NodeID, project))
		if err != nil {
			return err
		}
		if !valid {
			return reject("saved merger is not a session of this project")
		}
	}
	// The shipped deletion trigger resets merger routing. Preserve those
	// edges inside this transaction so their own guarded undo can run next.
	type edge struct{ source, target, kind, mode, rule, sourceKind, targetKind string }
	rows, err := tx.Query(`SELECT source,target,kind,mode,rule,source_kind,target_kind FROM graph_edges WHERE target=? AND source IN ('/delivery/merger','/delivery/caller') AND kind<>'accepts'`, project)
	if err != nil {
		return err
	}
	var edges []edge
	for rows.Next() {
		var e edge
		if err := rows.Scan(&e.source, &e.target, &e.kind, &e.mode, &e.rule, &e.sourceKind, &e.targetKind); err != nil {
			rows.Close()
			return err
		}
		edges = append(edges, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE repos SET merger_session='',merger_node='' WHERE id=?`, project); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM graph_edges WHERE target=? AND source IN ('/delivery/merger','/delivery/caller') AND kind<>'accepts'`, project); err != nil {
		return err
	}
	for _, e := range edges {
		if _, err := tx.Exec(`INSERT INTO graph_edges(source,target,kind,mode,rule,source_kind,target_kind) VALUES(?,?,?,?,?,?,?)`, e.source, e.target, e.kind, e.mode, e.rule, e.sourceKind, e.targetKind); err != nil {
			return err
		}
	}
	for _, q := range saved {
		if _, err := tx.Exec(`UPDATE repos SET merger_node=?,merger_session=? WHERE id=?`, q.NodeID, q.SessionID, project); err != nil {
			return err
		}
		// A restored merger gets the Agent and edge a started merger has.
		if err := bindMergerAgentTx(tx, project, q.SessionID, s.now().UnixNano()); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.refreshDeliveryTasks()
	return nil
}
