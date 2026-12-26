package gateway

import (
	"context"
	"strings"

	storedb "github.com/niparis/agent-net/internal/db"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// WorkerPermissions is the permission level of workers started in a project
// (decision 0020): the owner's repo setting workers.sandbox_level, else the
// network default (decision 0022).
func (s *Store) WorkerPermissions(_ string, project string) (string, error) {
	r, err := s.workerPermissionReader()
	if err != nil {
		return "", err
	}
	return r.permissions(project)
}

// permissionReader answers WorkerPermissions for many projects from one read
// of the graph names and the settings.
type permissionReader struct {
	names map[string][]string
	snap  settings.Snapshot
}

func (s *Store) workerPermissionReader() (*permissionReader, error) {
	return s.workerPermissionReaderCtx(context.Background())
}

// workerPermissionReaderCtx reads worker project names and settings on the read
// pool (never the writer) and records them into ctx for readRecorded.
func (s *Store) workerPermissionReaderCtx(ctx context.Context) (*permissionReader, error) {
	q := storedb.ForRead(ctx, s.db)
	names, err := workerProjectNamesCurrent(q)
	if err != nil {
		return nil, err
	}
	snap, err := s.settingsSnapshotCtx(ctx)
	if err != nil {
		return nil, err
	}
	return &permissionReader{names, snap}, nil
}

func (r *permissionReader) permissions(project string) (string, error) {
	key := strings.ToLower(strings.TrimSpace(project))
	matches := r.names[key]
	if len(matches) > 1 {
		return "", reject("ambiguous project %q: graph names differ only by case", key)
	}
	if len(matches) == 1 {
		project = matches[0]
	} else {
		project = key
	}
	return protocol.WorkerPermissionsOrDefault(r.snap.String(workerSandboxKey, settings.Where{Repo: project})), nil
}

// agentViewInputs is the graph and the settings snapshot an agent view is
// built from. A request reads them once and passes them down, so a view does
// not rebuild the graph for each step. Callers must not change them.
type agentViewInputs struct {
	graph protocol.Graph
	snap  settings.Snapshot
}

func (s *Store) agentViewInputs() (agentViewInputs, error) {
	var in agentViewInputs
	var err error
	if in.snap, err = s.SettingsSnapshot(); err != nil {
		return in, err
	}
	in.graph, err = s.Graph()
	return in, err
}
