package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/niparis/agent-net/internal/protocol"
)

const MergerFirstMessage = `You are this project's merger. You own getting ready changes tested and merged, fast and safe. You own the health of the default branch's tests and the speed of its suite: a broken or flaky test is yours to fix, and a slow suite is yours to make faster, each through a worker and a normal reviewed change. A change's own failing test goes back to that change's author: never write features to make a test pass. Run every local test suite through agent-net test-run, which takes this machine's test slot.

Safety lines:
- Push only a tested tip. Never force-push, retag or delete tags.
- Never delete, skip or loosen a test to make a run pass.
- Never use the owner's checkout or another session's worktree.
- Never commit build outputs, binaries or secrets.
- Report every step with hashes read from git.
- If you need the owner's decision, send one request to the chief of staff with agent_message_send, with your recommendation, and keep working on everything that does not depend on it.`

// Resolve only registered project folders, including projects on another machine.
func (d *Daemon) mergerProject(ctx context.Context, p protocol.SessionStartRequest) (protocol.ProjectView, string, error) {
	if p.Project == "" || p.Path != "" {
		return protocol.ProjectView{}, "", errors.New("merger needs a registered project")
	}
	node, err := d.sessionStartMachine(ctx, p)
	if err != nil {
		return protocol.ProjectView{}, "", err
	}
	if node == "" {
		node = d.cfg.NodeID
	}
	raw, err := d.call(ctx, "query.projects", protocol.QueryProjects{})
	if err != nil {
		return protocol.ProjectView{}, "", err
	}
	var projects protocol.ProjectsResult
	if err := json.Unmarshal(raw, &projects); err != nil {
		return protocol.ProjectView{}, "", err
	}
	var found *protocol.ProjectView
	for _, project := range projects.Projects {
		if project.NodeID != node && project.Hostname != node {
			continue
		}
		if project.Name != p.Project {
			continue
		}
		if found != nil {
			return protocol.ProjectView{}, "", errors.New("merger project is ambiguous on this machine")
		}
		copy := project
		found = &copy
	}
	if found == nil {
		return protocol.ProjectView{}, "", errors.New("merger needs an existing registered project on that machine")
	}
	return *found, found.NodeID, nil
}

// setMerger registers session as the project's merger, or ends the role when
// session is empty, and then ends the session that held it. A merger is a
// session that works the queue, so clearing the role alone would leave two
// mergers on one queue. The gateway gives the claimed steps back when it moves
// the role. The old session is stopped on whichever machine holds it, and its
// test-run suite dies with it. The stop comes after the role moves, so the old
// merger can no longer claim or report a step while it ends.
// It returns the session it ended, or "". When the role moved but the old
// session would not stop, the error is an errMergerNotStopped.
func (d *Daemon) setMerger(ctx context.Context, project, node, session, by string) (string, error) {
	previous, err := d.mergerSession(ctx, project)
	if err != nil {
		return "", err
	}
	if _, err := d.call(ctx, "merger.set", map[string]any{"project": project, "node_id": node, "session_id": session, "configure": true, "by": by, "owner_session": d.ownerSessionID()}); err != nil {
		return "", err
	}
	if previous == "" || previous == session {
		return "", nil
	}
	view, err := d.agentView(ctx, previous)
	if err != nil || !view.Online {
		return "", nil
	}
	if _, err := d.sessionStop(ctx, previous); err != nil {
		return previous, &errMergerNotStopped{session: previous, err: err}
	}
	return previous, nil
}

// errMergerNotStopped says the merger role moved but the old merger's session
// is still running. The role change stands.
type errMergerNotStopped struct {
	session string
	err     error
}

func (e *errMergerNotStopped) Error() string {
	return fmt.Sprintf("the merger role moved, but the old merger session %s is still running and could not be stopped: %v. Stop it with session_change action stop", e.session, e.err)
}

func (e *errMergerNotStopped) Unwrap() error { return e.err }

// mergerSession is the session that is the project's merger now, or "".
func (d *Daemon) mergerSession(ctx context.Context, project string) (string, error) {
	raw, err := d.call(ctx, "merger.get", map[string]any{"project": project, "owner_session": d.ownerSessionID()})
	if err != nil {
		return "", err
	}
	var current []protocol.MergerSetRequest
	if err := json.Unmarshal(raw, &current); err != nil {
		return "", err
	}
	for _, m := range current {
		if m.Project == project {
			return m.SessionID, nil
		}
	}
	return "", nil
}

var unsafeFolderChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// mergerFolder is the merger's own git worktree of the project:
// <state>/mergers/<project>, outside the project folder. Claude Code keeps a
// session's memory by folder, so a merger in the lead's folder shared the
// lead's memory (decision 0157). The worktree is detached: the merger checks
// out and merges branches itself. A later start reuses it.
func (d *Daemon) mergerFolder(ctx context.Context, projectPath, project string) (string, error) {
	name := unsafeFolderChars.ReplaceAllString(project, "-")
	if name == "" || name == "." || name == ".." {
		return "", fmt.Errorf("cannot make a merger folder for project %q", project)
	}
	dir := filepath.Join(d.cfg.StateDir, "mergers", name)
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		return dir, nil
	}
	if !isGitRepo(ctx, projectPath) {
		return "", fmt.Errorf("a merger needs a git repository with a commit: %s", projectPath)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return "", err
	}
	if _, err := gitOutWithContext(ctx, projectPath, "worktree", "add", "--detach", dir, "HEAD"); err != nil {
		return "", fmt.Errorf("cannot make the merger folder: %w", err)
	}
	if err := d.copyWorktreeSkills(ctx, projectPath, dir); err != nil {
		return "", err
	}
	d.markOwnerWorktree(dir)
	return dir, nil
}
