package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

const MergerFirstMessage = `You are this project's merger. Claim test and merge step tasks for this project with agent_step_claim. At start and after any context compaction, list this project's open changes with agent_changes_find and claim every ready test or merge step you own; do not rely only on task messages. Never force-push, retag or delete tags. Each step task includes its contract: follow it. Run every local test suite through agent-net test-run -- <command>: it takes the machine's test slot and sets parallelism and the timeout. Run independent suites side by side inside one call: one shell script that starts them and waits on all. Read the job count from AGENT_NET_TEST_JOBS. Keep one build target folder per toolchain, so test and release builds share the artifacts. In train mode, test each change locally with the targeted packages. Run CI once on the train tip. Cite that one run for every change in the train. When the tip fails, bisect locally to find the culprit before you re-push. For several ready independent changes when the project has CI, you may use a batch branch merge-batch-<n>. Check git diff --name-only for each change against its base and batch only changes with no overlapping files. Changes touching migrations, migrations.lock or sensitive paths, and changes that depend on each other (including stacked branches), always go one at a time in order. Merge each batch change in queue order with its own --no-ff merge commit. Run CI once on the batch tip and wait for it to pass on that exact commit before pushing the default branch. For each change, report test with commit set to the change head, the CI link in run, and the batch tip hash in fields.tested_commit. Fast-forward the default branch only to that tested batch tip, then report each merge with its own merge commit as merged_commit. Verify the batch tip contains every merge commit and each merge commit contains its change head. If CI fails, push nothing to the default branch; retry the batch changes one at a time in order (bisect), and report which change failed. After-merge steps still require evidence on each change's own merged commit; agent-net records the post-merge test from that run for the change whose merged commit is the tested tip. Retry a failed push a few times, then report fail. Never use the owner's checkout or another session's worktree. Never commit build outputs, binaries or secrets. Keep ordered files the project defines, such as migration lists, in order. Report every step with agent_step_report using hashes read from git. On a test failure, report fail with the reason; do not rewrite features to make tests pass. Never write features. Ask the caller when a change is unclear. A rejected or failed tool call is not an order to stop. Retry once, try another way, or skip that change and report the step fail with the reason; keep working the rest of the queue. You stop only when the owner says stop in plain words in your own session. Never sit idle while step tasks are ready. When you are blocked on one change, say so in one line to its caller and move to the next. If you need the owner's decision, send one request to the chief of staff with agent_message_send (one line, with your recommendation) and keep working on everything that does not depend on it.`

// mergerClaudeSettings gives a merger session the shared worker Go build
// cache. A merger builds and tests like a worker, and Claude Code takes the
// session environment from --settings env, not from the launching process.
func (d *Daemon) mergerClaudeSettings(folder string) string {
	settings, _ := json.Marshal(map[string]any{"env": d.mergerEnv(folder)})
	return string(settings)
}

// mergerEnv is the environment of a merger session: the shared worker Go build
// cache, and the Rust target folder of the merger's project. A merger builds
// and tests like a worker, and Rust builds need a folder that outlives the
// merger's worktree, which the next merge replaces.
func (d *Daemon) mergerEnv(folder string) map[string]string {
	env := map[string]string{"GOCACHE": d.workerGoCacheDir()}
	if target := d.mergerTargetDir(folder); target != "" {
		env["CARGO_TARGET_DIR"] = target
	}
	return env
}

// mergerTargetRoot holds one Rust target folder per project on this machine.
func (d *Daemon) mergerTargetRoot() string {
	return filepath.Join(d.cfg.StateDir, "merger-targets")
}

// mergerTargetDir is the CARGO_TARGET_DIR of the merger in folder. mergerFolder
// names a merger's folder after its project, so the folder's name names the
// target. The target sits beside the worktrees, not in them, so it outlives
// the worktree a build ran in. It is "" when the name cannot be a project's.
// Cargo keys the project's own crates by their path, so a new worktree path
// rebuilds those; the third-party crates in the folder are keyed by name and
// version and carry over.
func (d *Daemon) mergerTargetDir(folder string) string {
	name := filepath.Base(folder)
	if name == "" || name == "." || name == ".." || name == string(filepath.Separator) {
		return ""
	}
	return filepath.Join(d.mergerTargetRoot(), name)
}

// targetFolderStat is the size of the regular files under dir and the newest
// modification time of any entry in it.
func targetFolderStat(dir string) (int64, time.Time) {
	var size int64
	var newest time.Time
	_ = filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		if entry.Type().IsRegular() {
			size += info.Size()
		}
		return nil
	})
	return size, newest
}

// trimMergerTargets removes whole merger target folders once they are over
// maxBytes: the least recently written goes first, until the total is at or
// below lowBytes. The newest folder always stays, because it is the warm one of
// the latest merge. A folder written in the last goCacheSizeTrimFloor may hold a
// running build, so the trim stops there instead. The owner's own target
// folders are never here. It returns the bytes freed.
func (d *Daemon) trimMergerTargets(maxBytes, lowBytes int64) uint64 {
	if maxBytes <= 0 {
		return 0
	}
	if lowBytes <= 0 || lowBytes >= maxBytes {
		lowBytes = maxBytes * 2 / 3
	}
	entries, err := os.ReadDir(d.mergerTargetRoot())
	if err != nil {
		return 0
	}
	type targetFolder struct {
		path  string
		size  int64
		mtime time.Time
	}
	var folders []targetFolder
	var total int64
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(d.mergerTargetRoot(), entry.Name())
		size, mtime := targetFolderStat(path)
		folders = append(folders, targetFolder{path: path, size: size, mtime: mtime})
		total += size
	}
	if total <= maxBytes || len(folders) < 2 {
		return 0
	}
	sort.Slice(folders, func(i, j int) bool { return folders[i].mtime.Before(folders[j].mtime) })
	now := time.Now()
	var freed uint64
	// The last folder is the newest, and it stays.
	for _, f := range folders[:len(folders)-1] {
		if total <= lowBytes || now.Sub(f.mtime) < goCacheSizeTrimFloor {
			break
		}
		if err := removeWorkerFolder(f.path); err != nil {
			continue
		}
		total -= f.size
		freed += uint64(f.size)
	}
	if freed > 0 && d.log != nil {
		d.Logf("merger target trim: %d bytes freed, %d bytes left in %d folders (cap %d, low %d)", freed, total, len(folders), maxBytes, lowBytes)
	}
	return freed
}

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
