package gateway

import (
	"database/sql"
	"encoding/json"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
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
	needsDefault, err := s.MergerNeedsDefault(q.Project)
	if err != nil {
		return "", err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	// The session that held the role is stood down: its messages go to the
	// new merger, or to the project lead when the role ends.
	if err = tx.QueryRow(`SELECT merger_session FROM repos WHERE id=?`, q.Project).Scan(&previous); err != nil && err != sql.ErrNoRows {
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
		var valid int
		err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions s WHERE s.id=? AND s.node_id=? AND `+sessionRepoSQL+`=? AND s.worker='')`, q.SessionID, q.NodeID, q.Project).Scan(&valid)
		if err != nil {
			return "", err
		}
		if valid == 0 {
			return "", reject("merger must be a session of this project on this machine")
		}
		// A repo has one merger: a new registration replaces the old one.
		now := s.now().UnixNano()
		_, err = tx.Exec(`INSERT INTO repos(id,display_name,created_at,updated_at,merger_node,merger_session) VALUES(?,?,?,?,?,?)
			ON CONFLICT(id) DO UPDATE SET merger_node=excluded.merger_node,merger_session=excluded.merger_session`, q.Project, q.Project, now, now, q.NodeID, q.SessionID)
		if err == nil {
			err = bindMergerAgentTx(tx, q.Project, q.SessionID, s.now().UnixNano())
		}
		// Configure is merger_start: agent-net started this session.
		if err == nil && q.Configure {
			_, err = tx.Exec(`UPDATE sessions SET started_by=? WHERE id=?`, protocol.StartedByAgentNet, q.SessionID)
		}
	}
	if err != nil {
		return "", err
	}
	if q.Configure && q.SessionID != "" {
		_, err = tx.Exec(`UPDATE sessions SET name=?, name_fixed=1 WHERE id=?`, q.Project+" merger", q.SessionID)
		if err != nil {
			return "", err
		}
		if needsDefault {
			snap, err := settingsSnapshotTx(tx)
			if err != nil {
				return "", err
			}
			requires := append(snap.Strings("delivery.pipeline.merge.requires", settings.Where{Repo: q.Project}), "test:suite")
			value, _ := json.Marshal(requires)
			var previous string
			err = tx.QueryRow(`SELECT value FROM setting_values WHERE key='delivery.pipeline.merge.requires' AND level='repo' AND scope=? AND item=''`, q.Project).Scan(&previous)
			if err != nil && err != sql.ErrNoRows {
				return "", err
			}
			change := SettingsChange{Key: "delivery.pipeline.merge.requires", Level: "repo", Scope: q.Project, Value: value}
			if previous != "" {
				change.Expect = json.RawMessage(previous)
			}
			if _, err = s.writeSettingsTx(tx, []SettingsChange{change}, actor); err != nil {
				return "", err
			}
		}
		owner := "/delivery/merger"
		for _, kind := range []string{"accepts", "tests", "merges"} {
			source := owner
			if kind == "accepts" {
				source = "/delivery/caller"
			}
			rows, err := tx.Query(`SELECT source,mode,rule FROM graph_edges WHERE target=? AND kind=?`, q.Project, kind)
			if err != nil {
				return "", err
			}
			var previous []protocol.Edge
			for rows.Next() {
				e := protocol.Edge{To: q.Project, Kind: kind}
				if err := rows.Scan(&e.From, &e.Mode, &e.Rule); err != nil {
					rows.Close()
					return "", err
				}
				previous = append(previous, e)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return "", err
			}
			if _, err = tx.Exec(`DELETE FROM graph_edges WHERE target=? AND kind=?`, q.Project, kind); err != nil {
				return "", err
			}
			for _, e := range previous {
				raw, _ := json.Marshal(e)
				if err := graphRecord(tx, "edge", e.From, kind, string(raw), "", actor, s.now().UnixNano()); err != nil {
					return "", err
				}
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

// MergerNeedsDefault detects projects where testing was optional. All projects
// already have a default pipeline; merger setup makes its test a merge gate.
func (s *Store) MergerNeedsDefault(project string) (bool, error) {
	snap, err := s.SettingsSnapshot()
	if err != nil {
		return false, err
	}
	p, err := protocol.PipelineFromSettings(snap, project)
	if err != nil {
		return false, err
	}
	merge, have := p.Find(protocol.StepRef{Step: protocol.StepMerge})
	if !have {
		return true, nil
	}
	for _, req := range merge.Requires {
		if req.Step == protocol.StepTest && !req.AfterMerge {
			return false, nil
		}
	}
	return true, nil
}

// stopMergerTx ends routing for a project. Every @merger edge except accept
// goes back to the caller through the normal graph path, so graph history
// records the change and graph undo can restore it. Open tasks and queued
// notices follow, and every machine's registration is removed: a registration
// without routing would leave its session a merger that receives nothing.
func (s *Store) stopMergerTx(tx *sql.Tx, project, actor string) error {
	rows, err := tx.Query(`SELECT source,kind,mode,rule FROM graph_edges
 WHERE target=? AND source='/delivery/merger' AND kind<>'accepts'`, project)
	if err != nil {
		return err
	}
	var previous []protocol.Edge
	for rows.Next() {
		e := protocol.Edge{To: project}
		if err := rows.Scan(&e.From, &e.Kind, &e.Mode, &e.Rule); err != nil {
			rows.Close()
			return err
		}
		previous = append(previous, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, e := range previous {
		if _, err := tx.Exec(`DELETE FROM graph_edges WHERE source=? AND target=? AND kind=?`, e.From, e.To, e.Kind); err != nil {
			return err
		}
		old, _ := json.Marshal(e)
		if err := graphRecord(tx, "edge", e.From, e.Kind, string(old), "", actor, s.now().UnixNano()); err != nil {
			return err
		}
		if err := setEdgeTx(tx, protocol.Edge{From: "/delivery/caller", To: project, Kind: e.Kind}, actor, s.now().UnixNano()); err != nil {
			return err
		}
	}
	if err := resetStoppedMergerTasks(tx, project); err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE repos SET merger_session='',merger_node='' WHERE id=?`, project)
	return err
}

// A shipped session-delete trigger changes merger routing. Count registrations
// around a deletion so the new settings revision follows that trigger too.
func mergerRegistrations(tx *sql.Tx) (count int, err error) {
	err = tx.QueryRow(`SELECT COUNT(*) FROM repos WHERE merger_session<>''`).Scan(&count)
	return count, err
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
	if err := expireStepNotices(tx, `c.project=? AND t.owner_node='/merger'`, project); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE delivery_step_tasks SET owner_node=?,notices='{}',claimed_by='',urgent=1 WHERE owner_node='/merger'
 AND change_id IN (SELECT id FROM delivery_changes WHERE project=?)`, callerTaskOwner, project)
	return err
}

// expireStepNotices expires the queued notices of the tasks that match where,
// an expression over the aliases t (the task) and c (its change).
func expireStepNotices(tx *sql.Tx, where string, args ...any) error {
	_, err := tx.Exec(`UPDATE messages SET state='expired' WHERE state IN ('stored','dispatched','failed') AND id IN
 (SELECT d.value FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id JOIN json_each(t.notices) d WHERE `+where+`)`, args...)
	return err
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
	for _, step := range p.Steps {
		if step.Owner.Kind != protocol.OwnerMerger {
			continue
		}
		if err := expireStepNotices(tx, `c.project=? AND t.step=? AND t.for_step=? AND t.after_merge=? AND (t.after_merge=0 OR t.claimed_by='')`,
			project, step.Step, step.For, boolInt(step.AfterMerge)); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE delivery_step_tasks SET owner_node='/merger',notices='{}',claimed_by='',urgent=1 WHERE change_id IN
    (SELECT id FROM delivery_changes WHERE project=?) AND step=? AND for_step=? AND after_merge=? AND (after_merge=0 OR claimed_by='')`,
			project, step.Step, step.For, boolInt(step.AfterMerge)); err != nil {
			return err
		}
	}
	return nil
}
