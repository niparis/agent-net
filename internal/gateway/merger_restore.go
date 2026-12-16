package gateway

import (
	dborg "github.com/niparis/agent-net/internal/db/org"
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
	org := dborg.New(tx)
	edges, err := org.MergerRoutingEdges(stmtCtx, project)
	if err != nil {
		return err
	}
	if err := org.ClearRepoMerger(stmtCtx, project); err != nil {
		return err
	}
	if err := org.DeleteMergerRoutingEdges(stmtCtx, project); err != nil {
		return err
	}
	for _, e := range edges {
		if err := org.RestoreEdge(stmtCtx, dborg.RestoreEdgeParams(e)); err != nil {
			return err
		}
	}
	for _, q := range saved {
		if err := org.SetRepoMerger(stmtCtx, dborg.SetRepoMergerParams{MergerNode: q.NodeID, MergerSession: q.SessionID, ID: project}); err != nil {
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
