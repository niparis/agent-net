package workers

import (
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

const ScoresKey = "owner.model_scores"

func (s *Store) Scores() ([]protocol.ModelScore, error) {
	scores := []protocol.ModelScore{}
	_, err := ownerJSON(s.db, ScoresKey, &scores)
	return scores, err
}

// SetModelScore sets or clears one model and effort score in one
// transaction, so two writers never lose each other's change. The override is
// keyed by model plus effort; an empty effort is its own key and covers every
// effort of the model.
func (s *Store) SetModelScore(model, effort string, score *float64, actor string) ([]protocol.ModelScore, error) {
	effort = strings.ToLower(strings.TrimSpace(effort))
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	scores := []protocol.ModelScore{}
	if _, err := ownerJSON(tx, ScoresKey, &scores); err != nil {
		return nil, err
	}
	out := make([]protocol.ModelScore, 0, len(scores)+1)
	for _, s := range scores {
		if !strings.EqualFold(s.Match, model) || !strings.EqualFold(strings.TrimSpace(s.Effort), effort) {
			out = append(out, s)
		}
	}
	if score != nil {
		source := "cto"
		if actor == "owner" {
			source = "owner"
		}
		out = append(out, protocol.ModelScore{Match: model, Effort: effort, Score: *score, Source: source, SetAt: s.now().UnixNano()})
	}
	changed, err := s.deps.SetOwnerTx(tx, ScoresKey, out, actor)
	if err != nil {
		return out, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if changed && s.deps.SettingsNotify != nil {
		s.deps.SettingsNotify()
	}
	if err := s.RefreshPicker(); err != nil {
		return out, err
	}
	return out, nil
}

const DifficultyKey = "owner.difficulty_minimums"

func (s *Store) DifficultyMinimums() (map[string]float64, error) {
	out := map[string]float64{}
	_, err := ownerJSON(s.db, DifficultyKey, &out)
	return out, err
}

const WorkerProvidersKey = "owner.worker_providers"

func (s *Store) WorkerProviders() (out protocol.WorkerProviders, err error) {
	_, err = ownerJSON(s.db, WorkerProvidersKey, &out)
	return out, err
}

const ProtectedProvidersKey = "owner.protected_providers"

func (s *Store) ProtectedProviders() (out protocol.ProtectedProviders, err error) {
	out.Configured, err = ownerJSON(s.db, ProtectedProvidersKey, &out)
	return out, err
}

const WorkerFloorsKey = "owner.worker_floors"

func (s *Store) WorkerFloors() (out protocol.WorkerFloors, err error) {
	out.Configured, err = ownerJSON(s.db, WorkerFloorsKey, &out)
	return out, err
}
