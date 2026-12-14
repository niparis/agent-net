package workers

import (
	"sort"
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

const WorkerProfilesKey = "owner.worker_profiles"

func (s *Store) WorkerProfiles() ([]protocol.WorkerProfile, error) {
	profiles := []protocol.WorkerProfile{}
	_, err := ownerJSON(s.db, WorkerProfilesKey, &profiles)
	return profiles, err
}

func CleanMachines(in []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range in {
		m = strings.TrimSpace(m)
		if m == "" || seen[strings.ToLower(m)] {
			continue
		}
		seen[strings.ToLower(m)] = true
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

// profileSuccessNodes returns the machines where a profile started a worker
// before. Availability uses this history, never a scan of model lists.
func (s *Store) ProfileSuccessNodes(p protocol.WorkerProfile) (map[string]bool, error) {
	out := map[string]bool{}
	rows, err := s.db.Query(`SELECT DISTINCT node_id FROM worker_runs WHERE harness = ? AND model IN (?, ?) AND outcome <> ?`,
		p.Harness, p.Model, p.Selection().LegacyModel(), protocol.OutcomeFailed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var node string
		if err := rows.Scan(&node); err != nil {
			return nil, err
		}
		out[node] = true
	}
	return out, rows.Err()
}

// workerProfileActor is who a roster edit acts as. The daemon names the CTO
// when the CTO made the change; an empty field is the owner's own path.
func WorkerProfileActor(actor string) string {
	if actor == "" {
		return "owner"
	}
	return actor
}

// editWorkerProfiles stores the roster that edit returns. edit gets the stored
// roster, read in the same writer transaction as the write, so two edits never
// interleave. No lock is held while the writer is waited for. The notices run
// after the commit.
func (s *Store) EditWorkerProfiles(actor string, edit func([]protocol.WorkerProfile) ([]protocol.WorkerProfile, error)) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	profiles := []protocol.WorkerProfile{}
	if _, err := ownerJSON(tx, WorkerProfilesKey, &profiles); err != nil {
		return err
	}
	if profiles, err = edit(profiles); err != nil {
		return err
	}
	if profiles == nil {
		profiles = []protocol.WorkerProfile{} // JSON null is not a value
	}
	changed, err := s.deps.SetOwnerTx(tx, WorkerProfilesKey, profiles, actor)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if changed && s.deps.SettingsNotify != nil {
		s.deps.SettingsNotify()
	}
	return s.RefreshPicker()
}

func (s *Store) AddWorkerProfile(p protocol.WorkerProfile, actor string) error {
	return s.EditWorkerProfiles(actor, func(profiles []protocol.WorkerProfile) ([]protocol.WorkerProfile, error) {
		for i, other := range profiles {
			if strings.EqualFold(other.Name, p.Name) {
				p.Name = other.Name
				profiles[i] = p
				return profiles, nil
			}
		}
		return append(profiles, p), nil
	})
}

func (s *Store) RemoveWorkerProfile(name, actor string) error {
	return s.EditWorkerProfiles(actor, func(profiles []protocol.WorkerProfile) ([]protocol.WorkerProfile, error) {
		out := make([]protocol.WorkerProfile, 0, len(profiles))
		found := false
		for _, p := range profiles {
			if strings.EqualFold(p.Name, name) {
				found = true
			} else {
				out = append(out, p)
			}
		}
		if !found {
			return nil, reject("worker profile %q not found", name)
		}
		return out, nil
	})
}
