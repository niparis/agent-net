package gateway

import (
	"context"
	"database/sql"
	"strings"
	"unicode"

	storedb "github.com/niparis/agent-net/internal/db"
	dbnodes "github.com/niparis/agent-net/internal/db/nodes"
	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	"github.com/niparis/agent-net/internal/protocol"
)

// ProjectDisplayName reads the optional name while keeping the project identity.
func (s *Store) ProjectDisplayName(project string) (protocol.ProjectDisplayResult, error) {
	out := protocol.ProjectDisplayResult{Project: project}
	name, err := dbnodes.On(s.db).RepoDisplayName(stmtCtx, project)
	out.Name = name
	if err == sql.ErrNoRows {
		err = nil
	}
	return out, err
}

// projectDisplayNames is ProjectDisplayName for every project that has one.
func (s *Store) projectDisplayNames() (map[string]string, error) {
	return s.projectDisplayNamesCtx(context.Background())
}

func (s *Store) projectDisplayNamesCtx(ctx context.Context) (map[string]string, error) {
	rows, err := dbnodes.On(storedb.ForRead(ctx, s.db)).RepoDisplayNames(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, r := range rows {
		out[r.ID] = r.DisplayName
	}
	return out, nil
}

// SetProjectDisplayName saves an owner-chosen label; an empty label clears it.
func (s *Store) SetProjectDisplayName(project, name string, validate ...bool) (protocol.ProjectDisplayResult, error) {
	out := protocol.ProjectDisplayResult{Project: project}
	if !validGraphName(project) {
		return out, reject("invalid project identity")
	}
	name = strings.TrimSpace(name)
	if len(name) > protocol.ProjectMaxFieldLen {
		return out, reject("display name too long")
	}
	for _, r := range name {
		if !unicode.IsPrint(r) {
			return out, reject("invalid display name")
		}
	}
	exists, err := dbsessions.On(s.db).ProjectKnown(stmtCtx, project)
	if err != nil {
		return out, err
	}
	if !exists {
		return out, reject("unknown project %q", project)
	}
	if len(validate) > 0 && validate[0] {
		return out, nil
	}
	stored := name
	if stored == "" {
		stored = project
	}
	now := s.now().UnixNano()
	err = dbnodes.On(s.db).UpsertRepoDisplayName(stmtCtx, dbnodes.UpsertRepoDisplayNameParams{ID: project, DisplayName: stored, CreatedAt: now, UpdatedAt: now})
	out.Name = name
	return out, err
}
