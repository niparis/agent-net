package gateway

import (
	"context"
	"database/sql"

	dbdelivery "github.com/niparis/agent-net/internal/db/delivery"
	dborg "github.com/niparis/agent-net/internal/db/org"
	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	"github.com/niparis/agent-net/internal/protocol"
)

// SetMerger changes an assignment only through the owner gate.
func (s *Store) SetMerger(q protocol.MergerSetRequest, actor string) error {
	_, err := s.replaceMerger(q, actor)
	return err
}

// replaceMerger is SetMerger that also names the session that held the role,
// read in the same transaction, so that the daemon can end it.
func (s *Store) replaceMerger(q protocol.MergerSetRequest, actor string) (previous string, err error) {
	if !actorAllowed(actor, "rule") {
		return "", reject("only the owner may register a merger")
	}
	if q.Project == "" || q.NodeID == "" {
		return "", reject("merger needs project and node_id")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	// The session that held the role is stood down: its messages go to the
	// new merger, or to the project lead when the role ends.
	org := dborg.New(tx)
	if previous, err = org.RepoMergerSession(stmtCtx, q.Project); err != nil && err != sql.ErrNoRows {
		return "", err
	}
	if previous != q.SessionID {
		if err = standDownTx(tx, previous, stoodDownMerger, q.SessionID); err != nil {
			return "", err
		}
		if err = clearStoodDownTx(tx, q.SessionID); err != nil {
			return "", err
		}
	}
	if q.SessionID == "" {
		err = s.stopMergerTx(tx, q.Project, actor)
	} else {
		var valid bool
		valid, err = dbsessions.On(tx).IsRepoSession(stmtCtx, repoSession(q.SessionID, q.NodeID, q.Project))
		if err != nil {
			return "", err
		}
		if !valid {
			return "", reject("merger must be a session of this project on this machine")
		}
		// A repo has one merger: a new registration replaces the old one.
		now := s.now().UnixNano()
		err = org.RegisterRepoMerger(stmtCtx, dborg.RegisterRepoMergerParams{ID: q.Project, DisplayName: q.Project,
			CreatedAt: now, UpdatedAt: now, MergerNode: q.NodeID, MergerSession: q.SessionID})
		if err == nil {
			err = bindMergerAgentTx(tx, q.Project, q.SessionID, s.now().UnixNano())
		}
		// Configure is merger_start: agent-net started this session.
		if err == nil && q.Configure {
			err = dbsessions.On(tx).SetStartedBy(stmtCtx, dbsessions.SetStartedByParams{StartedBy: protocol.StartedByAgentNet, ID: q.SessionID})
		}
	}
	if err != nil {
		return "", err
	}
	if q.Configure && q.SessionID != "" {
		err = dbsessions.On(tx).SetOwnerName(stmtCtx, dbsessions.SetOwnerNameParams{Name: q.Project + " merger", ID: q.SessionID})
		if err != nil {
			return "", err
		}
		owner := "/delivery/merger"
		for _, kind := range []string{"accepts", "tests", "merges"} {
			source := owner
			if kind == "accepts" {
				source = "/delivery/caller"
			}
			if err = org.DeleteTargetEdges(stmtCtx, dborg.DeleteTargetEdgesParams{Target: q.Project, Kind: kind}); err != nil {
				return "", err
			}
			if err := setEdgeTx(tx, protocol.Edge{From: source, To: q.Project, Kind: kind}, actor, s.now().UnixNano()); err != nil {
				return "", err
			}
		}
		if err := resetConfiguredMergerTasks(tx, q.Project); err != nil {
			return "", err
		}
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	s.refreshDeliveryTasks()
	s.settingsNotify()
	return previous, nil
}

// stopMergerTx ends routing for a project. Every @merger edge except accept
// goes back to the caller through the normal graph path. Open tasks and queued
// notices follow, and every machine's registration is removed: a registration
// without routing would leave its session a merger that receives nothing.
func (s *Store) stopMergerTx(tx *sql.Tx, project, actor string) error {
	org := dborg.New(tx)
	previous, err := org.MergerStepEdges(stmtCtx, project)
	if err != nil {
		return err
	}
	for _, e := range previous {
		if err := org.DeleteEdge(stmtCtx, dborg.DeleteEdgeParams{Source: e.Source, Target: project, Kind: e.Kind}); err != nil {
			return err
		}
		if err := setEdgeTx(tx, protocol.Edge{From: "/delivery/caller", To: project, Kind: e.Kind}, actor, s.now().UnixNano()); err != nil {
			return err
		}
	}
	if err := resetStoppedMergerTasks(tx, project); err != nil {
		return err
	}
	return org.ClearRepoMerger(stmtCtx, project)
}

// A shipped session-delete trigger changes merger routing. Count registrations
// around a deletion so the new settings revision follows that trigger too.
func mergerRegistrations(tx *sql.Tx) (int, error) {
	count, err := dborg.New(tx).RegisteredMergerCount(stmtCtx)
	return int(count), err
}

func bumpRemovedMerger(tx *sql.Tx, before int) (bool, error) {
	after, err := mergerRegistrations(tx)
	if err != nil {
		return false, err
	}
	if after >= before {
		return false, nil
	}
	return true, bumpSettingsRevision(tx)
}

// resetStoppedMergerTasks expires queued @merger notices and returns every open
// @merger task of the project to the caller on every machine.
func resetStoppedMergerTasks(tx *sql.Tx, project string) error {
	ctx := context.Background()
	q := dbdelivery.New(tx)
	if err := q.ExpireStoppedMergerNotices(ctx, project); err != nil {
		return err
	}
	return q.ResetStoppedMergerTasks(ctx, dbdelivery.ResetStoppedMergerTasksParams{OwnerNode: callerTaskOwner, Project: project})
}

// Starting routing moves unfinished tasks whose configured pipeline owner is merger.
// Existing pre-merge claims are released as before; after-merge claims stay put.
func resetConfiguredMergerTasks(tx *sql.Tx, project string) error {
	snap, err := settingsSnapshotTx(tx)
	if err != nil {
		return err
	}
	p, err := protocol.PipelineFromSettings(snap, project)
	if err != nil {
		return err
	}
	ctx := context.Background()
	q := dbdelivery.New(tx)
	for _, step := range p.Steps {
		if step.Owner.Kind != protocol.OwnerMerger {
			continue
		}
		afterMerge := int64(boolInt(step.AfterMerge))
		if err := q.ExpireConfiguredMergerNotices(ctx, dbdelivery.ExpireConfiguredMergerNoticesParams{
			Project: project, Step: step.Step, ForStep: step.For, AfterMerge: afterMerge,
		}); err != nil {
			return err
		}
		if err := q.ReassignConfiguredMergerTasks(ctx, dbdelivery.ReassignConfiguredMergerTasksParams{
			Project: project, Step: step.Step, ForStep: step.For, AfterMerge: afterMerge,
		}); err != nil {
			return err
		}
	}
	return nil
}

// repoSession asks whether session is one of the project's own on the machine.
func repoSession(session, node, project string) dbsessions.IsRepoSessionParams {
	return dbsessions.IsRepoSessionParams{ID: session, NodeID: node, Project: sql.NullString{String: project, Valid: true}}
}
