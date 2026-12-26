package gateway

import (
	"context"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	storedb "github.com/niparis/agent-net/internal/db"
	dbnodes "github.com/niparis/agent-net/internal/db/nodes"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/repoinfo"
)

// The project registry. A row says that a folder on one machine is a project
// that workers may start sessions in, even if no session ever ran there. The
// machine's own daemon checks the folder before it asks for the row, so the
// gateway only checks the shape of what it is given.

// validProjectEntry cleans and checks one entry from a daemon.
func validProjectEntry(e protocol.ProjectEntry) (protocol.ProjectEntry, error) {
	for _, v := range []string{e.Name, e.Path, e.Remote, e.DefaultBranch} {
		if len(v) > protocol.ProjectMaxFieldLen {
			return e, reject("a project field is longer than %d bytes", protocol.ProjectMaxFieldLen)
		}
		for _, r := range v {
			if !unicode.IsPrint(r) {
				return e, reject("a project field has a control character")
			}
		}
	}
	if !filepath.IsAbs(e.Path) || filepath.Clean(e.Path) != e.Path {
		return e, reject("project path %q must be an absolute, clean path", e.Path)
	}
	if e.Name == "" {
		e.Name = filepath.Base(e.Path)
	}
	e.Remote = repoinfo.StripCredentials(e.Remote)
	return e, nil
}

// AddProjects registers entries on a node. An entry whose path is already
// registered on the node is not added again: its name, remote and default
// branch are refreshed, and the time it was last checked. With DryRun nothing
// is changed. The answer says which entries are new and which existed.
func (s *Store) AddProjects(nodeID string, in protocol.ProjectAdd) (protocol.ProjectAddResult, error) {
	res := protocol.ProjectAddResult{Added: []protocol.ProjectEntry{}, Existing: []protocol.ProjectEntry{}}
	if len(in.Projects) == 0 {
		return res, reject("no projects given")
	}
	if len(in.Projects) > protocol.ProjectMaxPerCall {
		return res, reject("at most %d projects per call", protocol.ProjectMaxPerCall)
	}
	var entries []protocol.ProjectEntry
	seen := map[string]bool{}
	for _, e := range in.Projects {
		e, err := validProjectEntry(e)
		if err != nil {
			return res, err
		}
		if !seen[e.Path] {
			seen[e.Path] = true
			entries = append(entries, e)
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return res, err
	}
	defer tx.Rollback()
	now := s.now().UnixNano()
	q := dbnodes.On(tx)
	for _, e := range entries {
		n, err := q.CountProjectsAt(stmtCtx, dbnodes.CountProjectsAtParams{NodeID: nodeID, Path: e.Path})
		if err != nil {
			return res, err
		}
		if n > 0 {
			res.Existing = append(res.Existing, e)
			if !in.DryRun {
				if err := q.UpdateProject(stmtCtx, dbnodes.UpdateProjectParams{Name: e.Name, Remote: e.Remote,
					DefaultBranch: e.DefaultBranch, CheckedAt: now, GraphExcluded: int64(graphExclusion(e.GraphExcluded, e.GraphChecked)),
					NodeID: nodeID, Path: e.Path}); err != nil {
					return res, err
				}
			}
			continue
		}
		res.Added = append(res.Added, e)
		if !in.DryRun {
			if err := q.InsertProject(stmtCtx, dbnodes.InsertProjectParams{NodeID: nodeID, Path: e.Path, Name: e.Name, Remote: e.Remote,
				DefaultBranch: e.DefaultBranch, AddedBySession: in.AddedBySession, AddedByHarness: in.AddedByHarness,
				AddedAt: now, CheckedAt: now, GraphExcluded: int64(graphExclusion(e.GraphExcluded, e.GraphChecked))}); err != nil {
				return res, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return res, err
	}
	if !in.DryRun {
		host := s.hostname(nodeID)
		for _, e := range res.Added {
			s.Event("project.added", nodeID, in.AddedBySession, "", strings.TrimPrefix(pairs("name", e.Name, "path", e.Path), " "))
			s.logf("project.added", "node", nodeID, "host", host, "session", in.AddedBySession,
				"harness", in.AddedByHarness, "name", e.Name, "path", e.Path, "remote", e.Remote)
		}
	}
	return res, nil
}

// RemoveProject deletes the registration of one project on a node, picked by
// path or, if no path is given, by name (case-insensitive). A name that fits
// several projects on the node is refused. A project that only has sessions
// (never registered) cannot be removed.
func (s *Store) RemoveProject(nodeID, name, path, byNode string, validate ...bool) (protocol.ProjectEntry, error) {
	var out protocol.ProjectEntry
	if path == "" && name == "" {
		return out, reject("give a project name or path")
	}
	found, arg, err := s.projectsAt(nodeID, name, path)
	if err != nil {
		return out, err
	}
	host := s.hostname(nodeID)
	switch len(found) {
	case 0:
		return out, reject("no registered project %q on %s", arg, host)
	case 1:
	default:
		var paths []string
		for _, e := range found {
			paths = append(paths, e.Path)
		}
		return out, reject("%d registered projects on %s are named %q; give the path: %s", len(found), host, arg, strings.Join(paths, ", "))
	}
	out = found[0]
	if len(validate) > 0 && validate[0] {
		return out, nil
	}
	if err := dbnodes.On(s.db).DeleteProject(stmtCtx, dbnodes.DeleteProjectParams{NodeID: nodeID, Path: out.Path}); err != nil {
		return out, err
	}
	s.Event("project.removed", byNode, "", "", strings.TrimPrefix(pairs("name", out.Name, "path", out.Path, "node", nodeID), " "))
	s.logf("project.removed", "node", byNode, "target", nodeID, "host", host, "name", out.Name, "path", out.Path)
	return out, nil
}

// projectsAt reads the registrations on a node by path or, with no path, by
// name, and says which of the two it looked for.
func (s *Store) projectsAt(nodeID, name, path string) (found []protocol.ProjectEntry, arg string, err error) {
	q := dbnodes.On(s.db)
	if path != "" {
		rows, err := q.ProjectsByPath(stmtCtx, dbnodes.ProjectsByPathParams{NodeID: nodeID, Path: path})
		for _, r := range rows {
			found = append(found, protocol.ProjectEntry{Path: r.Path, Name: r.Name, Remote: r.Remote, DefaultBranch: r.DefaultBranch})
		}
		return found, path, err
	}
	rows, err := q.ProjectsByName(stmtCtx, dbnodes.ProjectsByNameParams{NodeID: nodeID, Name: name})
	for _, r := range rows {
		found = append(found, protocol.ProjectEntry{Path: r.Path, Name: r.Name, Remote: r.Remote, DefaultBranch: r.DefaultBranch})
	}
	return found, name, err
}

// registeredProjects lists the registry as project rows, keeping only
// projects with the given name (case-insensitive) when name is set.
func (s *Store) registeredProjects(name string) ([]protocol.ProjectView, error) {
	return s.registeredProjectsCtx(context.Background(), name)
}

func (s *Store) registeredProjectsCtx(ctx context.Context, name string) ([]protocol.ProjectView, error) {
	rows, err := dbnodes.On(storedb.ForRead(ctx, s.db)).RegisteredProjects(ctx)
	if err != nil {
		return nil, err
	}
	var out []protocol.ProjectView
	for _, r := range rows {
		if name != "" && !strings.EqualFold(r.Name, name) {
			continue
		}
		out = append(out, protocol.ProjectView{NodeID: r.NodeID, Hostname: r.Hostname, Path: r.Path, Name: r.Name,
			Remote: r.Remote, DefaultBranch: r.DefaultBranch, Source: protocol.SourceRegistered,
			AddedBy: strings.TrimSpace(r.AddedByHarness + " " + r.AddedBySession),
			AddedAt: r.AddedAt / int64(time.Second), CheckedAt: r.CheckedAt / int64(time.Second),
			Worktrees: []string{}, Harnesses: []string{}})
	}
	return out, nil
}
