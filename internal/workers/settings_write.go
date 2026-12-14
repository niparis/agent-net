package workers

import (
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

// The owner's worker settings: the difficulty minimums, the worker providers,
// the protected providers and the worker floors. Each write is one settings
// transaction, and a changed value tells the gateway's settings watchers once.

// writeOwner stores ownerKey as one settings revision in one transaction. A
// value that equals the stored one writes nothing.
func (s *Store) writeOwner(key string, v any, actor string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	changed, err := s.deps.SetOwnerTx(tx, key, v, actor)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if changed && s.deps.SettingsNotify != nil {
		s.deps.SettingsNotify()
	}
	return nil
}

// SetDifficultyMinimums validates and stores the difficulty minimums.
func (s *Store) SetDifficultyMinimums(in map[string]float64, actor string) (map[string]float64, error) {
	if in == nil {
		return nil, reject("bad difficulty settings")
	}
	for k, v := range in {
		if _, ok := protocol.DifficultyMinimums[k]; !ok || v < 0 || v > 100 {
			return nil, reject("bad difficulty settings")
		}
	}
	if err := s.writeOwner(DifficultyKey, in, actor); err != nil {
		return nil, err
	}
	return in, nil
}

// normalizeProvider lowercases and trims a provider name and says whether it
// is one the owner may write.
func normalizeProvider(p string) (string, bool) {
	p = strings.ToLower(strings.TrimSpace(p))
	if p == "" || len(p) > 64 || strings.IndexFunc(p, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.')
	}) >= 0 {
		return p, false
	}
	return p, true
}

// SetWorkerProviders validates and stores the worker provider allowlist.
func (s *Store) SetWorkerProviders(in protocol.WorkerProviders, actor string) (protocol.WorkerProviders, error) {
	if len(in.Providers) > 128 {
		return in, reject("bad providers")
	}
	seen := map[string]bool{}
	for i, p := range in.Providers {
		p, ok := normalizeProvider(p)
		if !ok || seen[p] {
			return in, reject("bad provider")
		}
		seen[p] = true
		in.Providers[i] = p
	}
	if err := s.writeOwner(WorkerProvidersKey, in, actor); err != nil {
		return in, err
	}
	return in, nil
}

// SetProtectedProviders validates and stores the protected providers.
func (s *Store) SetProtectedProviders(in protocol.ProtectedProviders, actor string) (protocol.ProtectedProviders, error) {
	if len(in.Providers) > 128 || len(in.Reason) > 4096 {
		return in, reject("bad protected providers")
	}
	seen := map[string]bool{}
	for i, p := range in.Providers {
		p, ok := normalizeProvider(p)
		if !ok || seen[p] {
			return in, reject("bad provider")
		}
		seen[p] = true
		in.Providers[i] = p
	}
	in.Configured = true
	if err := s.writeOwner(ProtectedProvidersKey, in, actor); err != nil {
		return in, err
	}
	return in, nil
}

// SetWorkerFloors validates and stores the worker floors.
func (s *Store) SetWorkerFloors(in protocol.WorkerFloors, actor string) (protocol.WorkerFloors, error) {
	if len(in.Floors) > 128 {
		return in, reject("bad worker floors")
	}
	cleaned := make(map[string]int, len(in.Floors))
	for p, f := range in.Floors {
		p, ok := normalizeProvider(p)
		if !ok {
			return in, reject("bad provider")
		}
		if f < 0 || f > 95 {
			return in, reject("bad floor: must be 0-95")
		}
		if f > 0 {
			cleaned[p] = f
		}
	}
	in.Floors = cleaned
	in.Configured = true
	if err := s.writeOwner(WorkerFloorsKey, in, actor); err != nil {
		return in, err
	}
	return in, nil
}
