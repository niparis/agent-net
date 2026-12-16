package delivery

import (
	"encoding/json"

	dbdelivery "github.com/niparis/agent-net/internal/db/delivery"
	"github.com/niparis/agent-net/internal/protocol"
)

type callerAvailability struct {
	online, byParent, noLead bool
}

type callerInput struct {
	Change   string `json:"change"`
	ID       string `json:"id"`
	Revision int    `json:"revision"`
	Step     string `json:"step"`
	For      string `json:"for"`
	After    bool   `json:"after"`
}

func (s *Store) changeListCallers(changes []protocol.Change, owners map[string][]taskOwner) (map[stepKey]callerAvailability, error) {
	out := make(map[stepKey]callerAvailability)
	var callers []string
	for _, c := range changes {
		for _, task := range owners[c.ID] {
			if task.owner == callerTaskOwner && task.claimed == "" && (task.ref.Step == protocol.StepAccept || task.ref.Step == protocol.StepReview) {
				callers = append(callers, c.Caller)
				break
			}
		}
	}
	parents := map[string]string{}
	if len(callers) != 0 {
		var err error
		parents, err = s.deps.MergerLeadsForCallers(s.db, callers)
		if err != nil {
			return nil, err
		}
	}
	var inputs []callerInput
	for _, c := range changes {
		for _, task := range owners[c.ID] {
			if task.owner != callerTaskOwner || task.claimed != "" {
				continue
			}
			holder := c.Caller
			parent, byParent := parents[c.Caller]
			if byParent && (task.ref.Step == protocol.StepAccept || task.ref.Step == protocol.StepReview) {
				holder = parent
			} else {
				byParent = false
			}
			key := stepKey{c.ID, c.Revision, task.ref}
			out[key] = callerAvailability{byParent: byParent, noLead: holder == ""}
			inputs = append(inputs, callerInput{c.ID, holder, c.Revision, task.ref.Step, task.ref.For, task.ref.AfterMerge})
		}
	}
	if len(inputs) == 0 {
		return out, nil
	}
	raw, err := json.Marshal(inputs)
	if err != nil {
		return nil, err
	}
	liveness, err := dbdelivery.StepHolderLiveness(s.db, string(raw))
	if err != nil {
		return nil, err
	}
	for _, r := range liveness {
		key := stepKey{id: r.ChangeID, revision: int(r.Revision), ref: protocol.StepRef{Step: r.Step, For: r.ForStep, AfterMerge: r.AfterMerge != 0}}
		v := out[key]
		v.online = r.Online != 0
		out[key] = v
	}
	return out, nil
}

func (s *Store) changeListNodeOnline(pipelines map[string]protocol.Pipeline, owners map[string][]taskOwner) (map[string]bool, error) {
	names := map[string]bool{}
	for _, p := range pipelines {
		for _, step := range p.Steps {
			if step.Owner.Kind == protocol.OwnerNode {
				names[step.Owner.Node] = true
			}
		}
	}
	for _, tasks := range owners {
		for _, task := range tasks {
			if task.owner != callerTaskOwner && task.owner != mergerTaskOwner {
				names[task.owner] = true
			}
		}
	}
	out := make(map[string]bool)
	if len(names) == 0 {
		return out, nil
	}
	list := make([]string, 0, len(names))
	for name := range names {
		list = append(list, name)
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT DISTINCT `+dbdelivery.SessionRepoSQL+` FROM sessions s
		WHERE s.online=1 AND s.worker='' AND s.harness NOT IN ('owner','bot','cto')
		AND `+dbdelivery.SessionRepoSQL+` IN (SELECT value FROM json_each(?))`, string(raw))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

func (s *Store) changeListMergerOnline(changes []protocol.Change) (map[string]bool, error) {
	out := make(map[string]bool)
	if len(changes) == 0 {
		return out, nil
	}
	projects := make([]string, 0, len(changes))
	for _, c := range changes {
		projects = append(projects, c.Project)
	}
	raw, err := json.Marshal(projects)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT pm.id FROM repos pm JOIN sessions s ON s.id=pm.merger_session AND s.online=1
		WHERE pm.id IN (SELECT value FROM json_each(?))`, string(raw))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var project string
		if err := rows.Scan(&project); err != nil {
			return nil, err
		}
		out[project] = true
	}
	return out, rows.Err()
}
