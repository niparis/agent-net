package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/claudetrust"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// Cleanup uses the network schedule, read at daemon startup.
func (d *Daemon) cleanupLoop(ctx context.Context) {
	timer := time.NewTimer(d.SettingsSnapshot().Duration("delivery.cleanup_first_delay", settings.Where{}))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			d.cleanupProjects(ctx)
			timer.Reset(d.SettingsSnapshot().Duration("delivery.cleanup_interval", settings.Where{}))
		}
	}
}

// runEvery calls fn after first, then every interval, until ctx ends.
func runEvery(ctx context.Context, first, every time.Duration, fn func()) {
	t := time.NewTimer(first)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			fn()
			t.Reset(every)
		}
	}
}

func (d *Daemon) cleanupNow() time.Time {
	if d.testCleanupNow != nil {
		return d.testCleanupNow()
	}
	if d.cfg.testCleanupNow != nil {
		return d.cfg.testCleanupNow()
	}
	return time.Now()
}

func checkProjectWorkTree(ctx context.Context, projectPath string) error {
	fi, err := os.Stat(projectPath)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("not a directory: %s", projectPath)
	}
	out, err := gitOut(ctx, projectPath, "rev-parse", "--is-inside-work-tree")
	var ge *workerGitError
	if errors.As(err, &ge) && strings.Contains(ge.stderr, "not a git repository") {
		return errNotGitRepo
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) != "true" {
		return errNotGitRepo
	}
	return nil
}

// errNotGitRepo marks a registered folder that is not a git repository, such
// as a home folder. Cleanup has nothing to do there, so it is not a failure.
var errNotGitRepo = errors.New("not a git repository")

func (d *Daemon) shouldLogProjectCleanup(project string, now time.Time) bool {
	d.cleanupLogMu.Lock()
	defer d.cleanupLogMu.Unlock()
	if d.cleanupProjectLogs == nil {
		d.cleanupProjectLogs = make(map[string]time.Time)
	}
	last, ok := d.cleanupProjectLogs[project]
	if !ok || now.Sub(last) >= 24*time.Hour {
		d.cleanupProjectLogs[project] = now
		return true
	}
	return false
}

func (d *Daemon) shouldLogWorktreeError(path, errText string, now time.Time) bool {
	d.cleanupLogMu.Lock()
	defer d.cleanupLogMu.Unlock()
	if d.cleanupWorktreeLogs == nil {
		d.cleanupWorktreeLogs = make(map[worktreeErrKey]time.Time)
	}
	key := worktreeErrKey{path: filepath.Clean(path), err: errText}
	last, ok := d.cleanupWorktreeLogs[key]
	if !ok || now.Sub(last) >= 24*time.Hour {
		d.cleanupWorktreeLogs[key] = now
		return true
	}
	return false
}

func (d *Daemon) cleanupProjects(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	queryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, err := d.call(queryCtx, "query.projects", struct{}{})
	if err != nil {
		return
	}
	var result protocol.ProjectsResult
	if json.Unmarshal(raw, &result) != nil {
		return
	}
	for _, p := range result.Projects {
		if ctx.Err() != nil {
			// The daemon is shutting down. A canceled git command is not a
			// cleanup failure, and repeating it for every project and worktree
			// would fill the log with one line each.
			return
		}
		if p.NodeID != d.cfg.NodeID {
			continue
		}
		now := d.cleanupNow()
		// A missing folder is logged when it goes missing and when it comes
		// back, not on every pass. Nothing is deleted or unregistered here.
		missing := folderMissing(p.Path)
		if d.cleanupMissing.change(p.Path, missing) {
			if missing {
				d.Logf("worker.cleanup project=%q error=%v", p.Path, errFolderMissing)
			} else {
				d.Logf("worker.cleanup project=%q: the folder is back", p.Path)
			}
		}
		if missing {
			continue
		}
		if projErr := checkProjectWorkTree(ctx, p.Path); projErr != nil {
			if ctx.Err() != nil {
				return
			}
			if errors.Is(projErr, errNotGitRepo) {
				continue
			}
			if d.log != nil && d.shouldLogProjectCleanup(p.Path, now) {
				d.Logf("worker.cleanup project=%q error=%v", p.Path, projErr)
			}
			continue
		}
		if err := d.observeLegacyWorktrees(ctx, p.Path, now); err != nil {
			if ctx.Err() != nil {
				return
			}
			if d.log != nil && d.shouldLogProjectCleanup(p.Path, now) {
				d.Logf("worker.cleanup project=%q error=%v", p.Path, err)
			}
			continue
		}
		rows, err := d.st.cleanupWorktrees(p.Path)
		if err != nil {
			continue
		}
		for _, row := range rows {
			if ctx.Err() != nil {
				return
			}
			if err := d.cleanupWorktree(ctx, row, now); err != nil && d.log != nil {
				if d.shouldLogWorktreeError(row.Path, err.Error(), now) {
					d.Logf("worker.worktree_cleanup path=%q error=%v", row.Path, err)
				}
			}
		}
		if ctx.Err() != nil {
			return
		}
		if err := d.cleanupProjectWorktrees(ctx, p.Path, p.DefaultBranch, now); err != nil && d.log != nil {
			if ctx.Err() != nil {
				return
			}
			if d.shouldLogProjectCleanup(p.Path, now) {
				d.Logf("worker.cleanup project=%q error=%v", p.Path, err)
			}
		}
	}
}

type registeredWorktree struct {
	path     string
	head     string
	branch   string // full ref, e.g. "refs/heads/foo"
	detached bool
	bare     bool
	locked   bool
	prunable bool
}

// parseWorktreeListPorcelain parses `git worktree list --porcelain -z`.
func parseWorktreeListPorcelain(data string) []registeredWorktree {
	var out []registeredWorktree
	var cur registeredWorktree
	has := false
	flush := func() {
		if has && cur.path != "" {
			out = append(out, cur)
		}
		cur = registeredWorktree{}
		has = false
	}
	for _, field := range strings.Split(data, "\x00") {
		switch {
		case field == "":
			flush()
		case strings.HasPrefix(field, "worktree "):
			flush()
			cur.path = strings.TrimPrefix(field, "worktree ")
			has = true
		case strings.HasPrefix(field, "HEAD "):
			cur.head = strings.TrimPrefix(field, "HEAD ")
		case strings.HasPrefix(field, "branch "):
			cur.branch = strings.TrimPrefix(field, "branch ")
		case field == "detached":
			cur.detached = true
		case field == "bare":
			cur.bare = true
		case field == "locked" || strings.HasPrefix(field, "locked "):
			cur.locked = true
		case field == "prunable" || strings.HasPrefix(field, "prunable "):
			cur.prunable = true
		}
	}
	flush()
	return out
}

// cleanupOriginDefaultRef returns refs/remotes/origin/<default> when the
// repo's default branch exists on origin, or "" when it cannot be determined.
func cleanupOriginDefaultRef(ctx context.Context, dir, configured string) string {
	branch := cleanupDefaultBranch(ctx, dir, configured)
	if branch == "" {
		return ""
	}
	ref := "refs/remotes/origin/" + branch
	if _, err := gitOut(ctx, dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err != nil {
		return ""
	}
	return ref
}

// worktreeWrittenSince reports whether any file or folder inside dir was
// written after since. Any stat or walk error returns true with the error so
// callers keep the worktree when unsure.
func worktreeWrittenSince(dir string, since time.Time) (bool, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return true, err
	}
	if info.ModTime().After(since) {
		return true, nil
	}
	recent := false
	var walkErr error
	_ = filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			walkErr = err
			recent = true
			return filepath.SkipAll
		}
		fi, err := entry.Info()
		if err != nil {
			walkErr = err
			recent = true
			return filepath.SkipAll
		}
		if fi.ModTime().After(since) {
			recent = true
			return filepath.SkipAll
		}
		return nil
	})
	return recent, walkErr
}

// pathWithinDir checks whether path p (which may be a deleted path) is inside dir.
func pathWithinDir(p, dir string) bool {
	if processCWDWithin(p, dir) {
		return true
	}
	pClean := filepath.Clean(strings.TrimSuffix(p, " (deleted)"))
	dirClean := filepath.Clean(dir)
	return sessionLeftover(nil, pClean, "", dirClean)
}

func (d *Daemon) inMergersDir(path string) bool {
	if d.cfg.StateDir == "" || path == "" {
		return false
	}
	return pathWithinDir(path, filepath.Join(d.cfg.StateDir, "mergers"))
}

func (d *Daemon) cleanupOpenPaths() ([]string, error) {
	if d.cfg.testCleanupOpenPaths != nil {
		return d.cfg.testCleanupOpenPaths()
	}
	return osProcessOpenPaths()
}

// cleanupProjectWorktrees removes idle, clean, unlocked linked worktrees
// outside daemon/worktrees whose branch or detached HEAD is merged into the
// a remote-tracking branch or landed on origin's default branch, and prunes stale entries.
// When any check is unsure or fails, the worktree is kept.
func (d *Daemon) cleanupProjectWorktrees(ctx context.Context, projectPath, configuredDefault string, now time.Time) error {
	if ctx.Err() != nil {
		return nil
	}
	data, err := gitOut(ctx, projectPath, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return err
	}
	worktrees := parseWorktreeListPorcelain(data)
	if len(worktrees) <= 1 {
		return nil
	}
	defaultRef := cleanupOriginDefaultRef(ctx, projectPath, configuredDefault)
	since := now.Add(-orphanAgentNetTmpAge)
	wtRoot := d.worktreesDir()

	var (
		needsPrune  bool
		cwdsLoaded  bool
		cwds        []string
		cwdsErr     error
		opensLoaded bool
		openPaths   []string
		opensErr    error
	)

	for i, wt := range worktrees {
		if ctx.Err() != nil {
			return nil
		}
		if i == 0 || wt.bare || sameDir(wt.path, projectPath) {
			continue
		}
		if wt.locked {
			continue
		}
		if wt.prunable {
			needsPrune = true
			continue
		}
		info, err := os.Lstat(wt.path)
		if os.IsNotExist(err) {
			needsPrune = true
			continue
		}
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if d.inWorktreesDir(wt.path) || (wtRoot != "" && pathWithinDir(wt.path, wtRoot)) {
			continue
		}
		if d.isOwnerWorktree(wt.path) || d.inMergersDir(wt.path) {
			continue
		}
		if d.liveWorktree(orphanRecord{path: wt.path}) {
			continue
		}
		head, err := gitOut(ctx, wt.path, "rev-parse", "--verify", "HEAD^{commit}")
		if err != nil || head == "" || (wt.head != "" && head != wt.head) {
			continue
		}
		if !cleanupProjectWorktreeLanded(ctx, projectPath, head, defaultRef) {
			continue
		}
		recent, err := worktreeWrittenSince(wt.path, since)
		if err != nil || recent {
			continue
		}
		dirty, err := cleanupHoldsWork(ctx, wt.path)
		if err != nil || dirty {
			continue
		}
		if !cwdsLoaded {
			cwds, cwdsErr = d.cleanupProcessCWDs()
			cwdsLoaded = true
		}
		if cwdsErr != nil {
			if d.log != nil && d.shouldLogWorktreeError(wt.path, cwdsErr.Error(), now) {
				d.Logf("project.worktree_cleanup path=%q error=%v", wt.path, cwdsErr)
			}
			continue
		}
		inUse := false
		for _, cwd := range cwds {
			if pathWithinDir(cwd, wt.path) {
				inUse = true
				break
			}
		}
		if inUse {
			continue
		}
		if !opensLoaded {
			openPaths, opensErr = d.cleanupOpenPaths()
			opensLoaded = true
		}
		if opensErr != nil {
			if d.log != nil && d.shouldLogWorktreeError(wt.path, opensErr.Error(), now) {
				d.Logf("project.worktree_cleanup path=%q error=%v", wt.path, opensErr)
			}
			continue
		}
		for _, p := range openPaths {
			if pathWithinDir(p, wt.path) {
				inUse = true
				break
			}
		}
		if inUse {
			continue
		}
		if d.liveWorktree(orphanRecord{path: wt.path}) {
			continue
		}
		size := folderBytes(wt.path)
		makeWritable(wt.path)
		if _, err := gitOut(ctx, projectPath, "worktree", "remove", "--force", wt.path); err != nil {
			if _, statErr := os.Lstat(wt.path); os.IsNotExist(statErr) {
				needsPrune = true
				continue
			}
			if d.log != nil && d.shouldLogWorktreeError(wt.path, err.Error(), now) {
				d.Logf("project.worktree_cleanup path=%q error=%v", wt.path, err)
			}
			continue
		}
		needsPrune = true
		if d.log != nil {
			d.Logf("project.worktree_cleanup path=%q branch=%q head=%s freed=%d", wt.path, strings.TrimPrefix(wt.branch, "refs/heads/"), shortCommit(head), size)
		}
	}
	if needsPrune && ctx.Err() == nil {
		if _, err := gitOut(ctx, projectPath, "worktree", "prune"); err != nil {
			return err
		}
	}
	return nil
}

// cleanupProjectWorktreeLanded checks for a remote copy or evidence that
// committed content reached the origin branch after a rewrite.
func cleanupProjectWorktreeLanded(ctx context.Context, dir, head, ref string) bool {
	remote, err := gitOut(ctx, dir, "for-each-ref", "--format=%(refname)", "--contains", head, "refs/remotes/")
	if err != nil {
		return false
	}
	if remote != "" {
		return true
	}
	if ref == "" {
		return false
	}
	base, err := gitOut(ctx, dir, "merge-base", head, ref)
	if err != nil || base == "" {
		return false
	}
	// git cherry omits merge commits, which may contain conflict resolutions.
	merges, err := gitOut(ctx, dir, "rev-list", "--merges", ref+".."+head)
	if err != nil {
		return false
	}
	if merges == "" && cleanupCherryMerged(ctx, dir, head, ref) {
		return true
	}
	if merges == "" {
		return false
	}
	// A rewritten merge can instead be proved by an identical complete tree.
	tree, err := gitOut(ctx, dir, "rev-parse", "--verify", head+"^{tree}")
	if err != nil || tree == "" {
		return false
	}
	trees, err := gitOut(ctx, dir, "log", "--format=%T", fmt.Sprintf("--max-count=%d", cleanupSquashCommits), ref, "--not", base)
	if err != nil {
		return false
	}
	for _, candidate := range strings.Split(trees, "\n") {
		if candidate == tree {
			return true
		}
	}
	return false
}

type worktreeErrKey struct {
	path, err string
}

type cleanupWorktree struct {
	ID, Project, Path, Branch, Harness string
	EndedAt, DirtyLoggedAt             time.Time
}

// cleanupBranch verifies a recorded worker branch without depending on the
// currently configured prefix, which may have changed after the run.
func cleanupBranch(branch, id string) bool {
	if branch == protocol.WorktreeBranch(id) {
		return true
	}
	if !strings.HasSuffix(branch, "/"+id) {
		return false
	}
	return validBranchPrefix(strings.TrimSuffix(branch, id))
}

// branchPrefixRE and validBranchPrefix are the rules a worker branch prefix had
// when an owner could set it. The setting is gone, but branches made under an
// old prefix are still cleaned up, so the rules stay here.
var branchPrefixRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*/$`)

func validBranchPrefix(prefix string) bool {
	return branchPrefixRE.MatchString(prefix) && !strings.Contains(prefix, "..") && !strings.Contains(prefix, "//") && !strings.Contains(prefix, "/.") && !strings.Contains(prefix, ".lock/")
}

// isWorktreePath says whether path is the worktree folder of a worker. git
// prints real paths, and the worktrees folder may be reached through a link
// (/tmp is one on macOS), so both the given and the real folder count.
func (d *Daemon) isWorktreePath(path, id string) bool {
	if path == filepath.Join(d.worktreesDir(), id) {
		return true
	}
	real, err := filepath.EvalSymlinks(d.worktreesDir())
	return err == nil && path == filepath.Join(real, id)
}

// keptLiveWorker is why a worktree stays while a worker or session uses it.
const keptLiveWorker = "in use by a live worker"

// logKeptWorktree says why a worktree past workers.keep_days stays, at most
// once a day for each reason.
func (d *Daemon) logKeptWorktree(w cleanupWorktree, reason string, now time.Time) {
	keep, limited := d.workerKeepDuration()
	if d.log == nil || !limited || w.EndedAt.Add(keep).After(now) {
		return
	}
	if _, err := os.Lstat(w.Path); err != nil {
		return
	}
	if d.shouldLogWorktreeError(w.Path, reason, now) {
		d.Logf("worker.worktree_cleanup path=%q kept=true reason=%q", w.Path, reason)
	}
}

// cleanupClaim reads the state that decides whether a worktree may go, under
// the admission lock and with no git command. It is false when a
// worker of that ID runs, a start uses the branch or may still come for it, or
// the row changed.
// With claim set it also marks the worker as being cleaned up, so a resume
// waits for the next pass instead of using a worktree that is going away.
func (d *Daemon) cleanupClaim(w cleanupWorktree, claim bool) (string, error) {
	d.qmu.Lock()
	defer d.qmu.Unlock()
	if d.startingBases[w.Branch] > 0 {
		return "its branch is used by a start in progress", nil
	}
	// Owner reads and reports take wmu, so the store is read before it. A
	// resume may slip in between: the caller reads the state again, with the
	// claim held, before it removes anything.
	if d.st != nil {
		var active int
		if err := d.st.db.QueryRow(`SELECT count(*) FROM workers WHERE id=? AND ended_reason=''`, w.ID).Scan(&active); err != nil {
			return "", err
		}
		if active != 0 {
			return keptLiveWorker, nil
		}
		var current int
		if err := d.st.db.QueryRow(`SELECT count(*) FROM cleanup_worktrees WHERE worker_id=? AND project=? AND path=? AND branch=? AND ended_at=? AND held_until<=?`, w.ID, w.Project, w.Path, w.Branch, w.EndedAt.UnixNano(), time.Now().UnixNano()).Scan(&current); err != nil {
			return "", err
		}
		if current == 0 {
			return "held for a queued start, or its cleanup record changed", nil
		}
	}
	if d.isOwnerWorktree(w.Path) {
		return "an owner worktree", nil
	}
	d.wmu.Lock()
	defer d.wmu.Unlock()
	if _, ok := d.workers[w.ID]; ok {
		return keptLiveWorker, nil
	}
	if claim && d.cleaningWorkers[w.ID] {
		return "another cleanup is working on it", nil
	}
	if claim {
		if d.cleaningWorkers == nil {
			d.cleaningWorkers = make(map[string]bool)
		}
		d.cleaningWorkers[w.ID] = true
	}
	return "", nil
}

// holdWorktrees keeps the worktree of an ended worker, and the worktree that
// holds a base branch, while a start that needs it waits at the gateway. The
// gateway drops a wait after workers.queue_timeout, so the hold ends then.
func (d *Daemon) holdWorktrees(project, id, branch string) {
	wait := d.SettingsSnapshot().Duration("workers.queue_timeout", settings.Where{Repo: project})
	if _, err := d.st.db.Exec(`UPDATE cleanup_worktrees SET held_until=? WHERE worker_id=? OR (branch=? AND ?<>'')`, time.Now().Add(wait).UnixNano(), id, branch, branch); err != nil {
		d.Logf("error where=hold_worktree worker=%s err=%q", id, err)
	}
}

func (d *Daemon) cleanupRelease(id string) {
	d.wmu.Lock()
	delete(d.cleaningWorkers, id)
	d.wmu.Unlock()
}

// leftoverRefPrefix holds side refs where expired dirty worktrees are saved
// before removal, without moving the worker's branch.
const leftoverRefPrefix = "refs/agent-net/leftover/"

// worktreeRemoveTimeout bounds `git worktree remove --force` for a large dirty
// worktree (~1 GB and 10,000 files) on a loaded machine.
const worktreeRemoveTimeout = 5 * time.Minute

// dirtyWorktreeKeptError marks a dirty worktree that must be kept on purpose
// (nested repo, dirty/diverged submodule, or unreadable directory).
type dirtyWorktreeKeptError struct {
	reason string
}

func (e *dirtyWorktreeKeptError) Error() string { return e.reason }

// worktreeUnreadableDir returns the first directory inside dir that cannot be
// read or searched, or ("", nil) when every directory is readable.
func worktreeUnreadableDir(dir string) (string, error) {
	var bad string
	var badErr error
	_ = filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			bad, badErr = path, walkErr
			return filepath.SkipAll
		}
		if entry.IsDir() {
			info, err := entry.Info()
			if err != nil {
				bad, badErr = path, err
				return filepath.SkipAll
			}
			if info.Mode().Perm()&0o500 != 0o500 {
				bad, badErr = path, fmt.Errorf("mode %o is not readable", info.Mode().Perm())
				return filepath.SkipAll
			}
		}
		return nil
	})
	return bad, badErr
}

// gitlinksInTree returns all mode-160000 (gitlink) entries in rev as path -> sha.
func gitlinksInTree(ctx context.Context, dir, rev string) (map[string]string, error) {
	out, err := gitOutWithContext(ctx, dir, "ls-tree", "-r", "-z", rev)
	if err != nil {
		return nil, err
	}
	links := make(map[string]string)
	for _, entry := range strings.Split(out, "\x00") {
		if entry == "" {
			continue
		}
		meta, path, ok := strings.Cut(entry, "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) == 3 && fields[0] == "160000" {
			links[path] = fields[2]
		}
	}
	return links, nil
}

// checkDirtyWorktreeGitlinks refuses to remove a worktree if the saved tree
// contains a gitlink that HEAD lacks (a nested git repo) or if any submodule
// has uncommitted changes or commits of its own.
func checkDirtyWorktreeGitlinks(ctx context.Context, wtPath, head, tree string) error {
	headLinks, err := gitlinksInTree(ctx, wtPath, head)
	if err != nil {
		return err
	}
	treeLinks, err := gitlinksInTree(ctx, wtPath, tree)
	if err != nil {
		return err
	}
	for path := range treeLinks {
		if _, ok := headLinks[path]; !ok {
			return &dirtyWorktreeKeptError{reason: fmt.Sprintf("nested git repository at %s", path)}
		}
	}
	for path, headSHA := range headLinks {
		if treeSHA, ok := treeLinks[path]; ok && treeSHA != headSHA {
			return &dirtyWorktreeKeptError{reason: fmt.Sprintf("submodule %s moved to commit %s", path, shortCommit(treeSHA))}
		}
		subDir := filepath.Join(wtPath, filepath.FromSlash(path))
		if _, err := os.Stat(filepath.Join(subDir, ".git")); err != nil {
			continue
		}
		status, err := gitOutWithContext(ctx, subDir, "status", "--porcelain=v1", "--untracked-files=all")
		if err != nil || status != "" {
			return &dirtyWorktreeKeptError{reason: fmt.Sprintf("submodule %s has uncommitted changes", path)}
		}
		subHead, err := gitOutWithContext(ctx, subDir, "rev-parse", "--verify", "HEAD")
		if err != nil || subHead != headSHA {
			return &dirtyWorktreeKeptError{reason: fmt.Sprintf("submodule %s has commits of its own", path)}
		}
		extra, err := gitOutWithContext(ctx, subDir, "rev-list", "--count", "--branches", "--not", headSHA)
		if err != nil || strings.TrimSpace(extra) != "0" {
			return &dirtyWorktreeKeptError{reason: fmt.Sprintf("submodule %s has local commits of its own", path)}
		}
	}
	return nil
}

// saveDirtyWorktreeRef snapshots every uncommitted change in wtPath (tracked
// modifications, staged changes, deletions, and untracked non-ignored files)
// into a commit parented on HEAD and stores it at refs/agent-net/leftover/<id>
// without moving the worker's branch or touching its real index. When the ref
// already exists, the old commit is kept as a second parent and update-ref
// checks the expected old value so an earlier save is never lost.
func saveDirtyWorktreeRef(ctx context.Context, project, wtPath, workerID, branch string) (string, string, error) {
	saveCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if bad, err := worktreeUnreadableDir(wtPath); err != nil {
		return "", "", &dirtyWorktreeKeptError{reason: fmt.Sprintf("unreadable directory %s: %v", bad, err)}
	}
	idxFile, err := os.CreateTemp("", "agent-net-leftover-index-*")
	if err != nil {
		return "", "", err
	}
	idxPath := idxFile.Name()
	_ = idxFile.Close()
	_ = os.Remove(idxPath)
	defer os.Remove(idxPath)

	env := []string{"GIT_INDEX_FILE=" + idxPath}
	head, err := gitOutWithContext(saveCtx, wtPath, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", "", err
	}
	if _, err := gitOutWithEnv(saveCtx, wtPath, env, "read-tree", head); err != nil {
		return "", "", err
	}
	if _, err := gitOutWithEnv(saveCtx, wtPath, env, "add", "-A"); err != nil {
		return "", "", err
	}
	tree, err := gitOutWithEnv(saveCtx, wtPath, env, "write-tree")
	if err != nil {
		return "", "", err
	}
	if err := checkDirtyWorktreeGitlinks(saveCtx, wtPath, head, tree); err != nil {
		return "", "", err
	}
	ref := leftoverRefPrefix + workerID
	oldRef, err := gitOutWithContext(saveCtx, project, "for-each-ref", "--format=%(objectname)", ref)
	if err != nil {
		return "", "", err
	}
	oldRef = strings.TrimSpace(oldRef)
	commitArgs := []string{"-c", "commit.gpgsign=false"}
	if v, _ := gitOutWithContext(saveCtx, wtPath, "config", "user.name"); v == "" {
		commitArgs = append(commitArgs, "-c", "user.name=agent-net")
	}
	if v, _ := gitOutWithContext(saveCtx, wtPath, "config", "user.email"); v == "" {
		commitArgs = append(commitArgs, "-c", "user.email=agent-net@localhost")
	}
	msg := fmt.Sprintf("agent-net: leftover changes from worker %s (%s)", workerID, branch)
	commitArgs = append(commitArgs, "commit-tree", tree, "-p", head)
	if oldRef != "" && oldRef != head {
		commitArgs = append(commitArgs, "-p", oldRef)
	}
	commitArgs = append(commitArgs, "-m", msg)
	sha, err := gitOutWithEnv(saveCtx, wtPath, env, commitArgs...)
	if err != nil {
		return "", "", err
	}
	if _, err := gitOutWithContext(saveCtx, project, "update-ref", ref, sha, oldRef); err != nil {
		return "", "", err
	}
	return ref, sha, nil
}

// cleanupWorktree removes clean ended worktrees on the worker's branch at once.
// A dirty worktree, or one whose HEAD left that branch, stays until
// workers.keep_days. Then uncommitted changes, and a detached HEAD that no
// branch or remote ref reaches, are saved to refs/agent-net/leftover/<id>
// before the removal. Branches are always kept.
func (d *Daemon) cleanupWorktree(ctx context.Context, w cleanupWorktree, now time.Time) error {
	if w.EndedAt.IsZero() {
		return nil
	}
	if !strings.HasPrefix(w.ID, "w_") || filepath.Base(w.ID) != w.ID || !cleanupBranch(w.Branch, w.ID) || !d.isWorktreePath(filepath.Clean(w.Path), w.ID) {
		return nil
	}
	// The state is read under the locks and the claim is taken there. The git
	// commands below run without them: a slow git (75 worktrees on a busy
	// machine) held up every resume and start. The claim keeps a resume of this
	// worker out, and the state is read again before anything is removed.
	if kept, err := d.cleanupClaim(w, true); err != nil {
		return err
	} else if kept != "" {
		d.logKeptWorktree(w, kept, now)
		return nil
	}
	defer d.cleanupRelease(w.ID)
	info, err := os.Lstat(w.Path)
	missing := os.IsNotExist(err)
	if err != nil && !missing {
		return err
	}
	branchRef := "refs/heads/" + w.Branch
	worktrees, err := gitOut(ctx, w.Project, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return err
	}
	checkedOutCount := 0
	var registered *registeredWorktree
	for _, wt := range parseWorktreeListPorcelain(worktrees) {
		if wt.branch == branchRef {
			checkedOutCount++
		}
		if !missing && sameDir(wt.path, w.Path) {
			registered = &wt
		}
	}
	if missing && checkedOutCount != 0 {
		return nil
	}
	if !missing && (!info.IsDir() || info.Mode()&os.ModeSymlink != 0 || registered == nil) {
		return nil
	}
	// The worker switched to another branch or detached HEAD.
	offBranch := registered != nil && registered.branch != branchRef
	if !missing && !offBranch && checkedOutCount != 1 {
		return nil
	}

	refs, err := gitOut(ctx, w.Project, "for-each-ref", "--format=%(refname)", "refs/heads/", "refs/remotes/")
	if err != nil {
		return err
	}
	found := false
	for _, ref := range strings.Split(refs, "\n") {
		if ref == branchRef {
			found = true
			break
		}
	}
	if !found && !offBranch {
		if missing && d.st != nil {
			_, err = d.st.db.Exec(`DELETE FROM cleanup_worktrees WHERE worker_id=? AND ended_at=?`, w.ID, w.EndedAt.UnixNano())
			return err
		}
		return nil
	}
	dirty := false
	if !missing {
		var err error
		dirty, err = cleanupHoldsWork(ctx, w.Path)
		if err != nil {
			return err
		}
		if dirty || offBranch {
			keep, keepLimited := d.workerKeepDuration()
			if !keepLimited || w.EndedAt.Add(keep).After(now) {
				if d.log != nil && (w.DirtyLoggedAt.IsZero() || now.Sub(w.DirtyLoggedAt) >= 24*time.Hour) {
					d.Logf("worker.worktree_cleanup path=%q dirty=%t off_branch=%t", w.Path, dirty, offBranch)
					if d.st != nil {
						_, err = d.st.db.Exec(`UPDATE cleanup_worktrees SET dirty_logged_at=? WHERE worker_id=? AND ended_at=?`, now.UnixNano(), w.ID, w.EndedAt.UnixNano())
						if err != nil {
							return err
						}
					}
				}
				return nil
			}
		}
	}
	var size int64
	_ = filepath.WalkDir(w.Path, func(_ string, e os.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			if info, err := e.Info(); err == nil {
				size += info.Size()
			}
		}
		return nil
	})
	// The git reads above ran with no lock. Read the state again before any
	// save or removal: a worker may have been registered or a start queued.
	if kept, err := d.cleanupClaim(w, false); err != nil {
		return err
	} else if kept != "" {
		d.logKeptWorktree(w, kept, now)
		return nil
	}
	if !missing {
		if d.liveWorktree(orphanRecord{id: w.ID, path: w.Path}) {
			d.logKeptWorktree(w, keptLiveWorker, now)
			return nil
		}
		cwds, err := d.cleanupProcessCWDs()
		if err != nil {
			return err
		}
		for _, cwd := range cwds {
			if processCWDWithin(cwd, w.Path) {
				d.logKeptWorktree(w, "a process is inside", now)
				return nil
			}
		}
	}
	reason := "ended"
	if offBranch {
		reason = "expired_off_branch"
	}
	leftoverRef, leftoverSHA := "", ""
	save := dirty
	if !save && registered != nil && registered.detached {
		// Removing the worktree would drop commits that only its HEAD reaches.
		reached, err := gitOut(ctx, w.Path, "for-each-ref", "--count=1", "--contains", "HEAD", "refs/heads/", "refs/remotes/")
		if err != nil {
			return err
		}
		save = reached == ""
	}
	if !missing && save {
		// A cut off `git worktree add` leaves git's own lock behind.
		if lock, locked := worktreeLockReason(ctx, w.Project, w.Path); locked {
			unlocked, err := d.unlockStaleInitLock(ctx, w.Project, w.Path, w.ID, now)
			if err != nil {
				return err
			}
			if !unlocked {
				d.logKeptWorktree(w, strings.TrimSuffix("locked: "+lock, ": "), now)
				return nil
			}
		}
		// Make unreadable folders readable before saving so their files reach
		// the leftover ref rather than being skipped and deleted.
		makeWritable(w.Path)
		var err error
		leftoverRef, leftoverSHA, err = saveDirtyWorktreeRef(ctx, w.Project, w.Path, w.ID, w.Branch)
		if err != nil {
			var kept *dirtyWorktreeKeptError
			if errors.As(err, &kept) {
				if d.log != nil && d.shouldLogWorktreeError(w.Path, kept.reason, now) {
					d.Logf("worker.worktree_cleanup path=%q kept=true reason=%q", w.Path, kept.reason)
				}
				return nil
			}
			return err
		}
		// Re-check liveness and cwd after the save, which may take seconds on
		// a large dirty tree.
		if kept, err := d.cleanupClaim(w, false); err != nil {
			return err
		} else if kept != "" {
			d.logKeptWorktree(w, kept, now)
			return nil
		}
		if d.liveWorktree(orphanRecord{id: w.ID, path: w.Path}) {
			d.logKeptWorktree(w, keptLiveWorker, now)
			return nil
		}
		cwds, err := d.cleanupProcessCWDs()
		if err != nil {
			return err
		}
		for _, cwd := range cwds {
			if processCWDWithin(cwd, w.Path) {
				d.logKeptWorktree(w, "a process is inside", now)
				return nil
			}
		}
		remCtx, cancel := context.WithTimeout(ctx, worktreeRemoveTimeout)
		_, err = gitOutWithContext(remCtx, w.Project, "worktree", "remove", "--force", w.Path)
		cancel()
		if err != nil {
			return err
		}
		if dirty {
			reason = "expired_dirty"
		}
	} else if !missing {
		// A directory that nobody may read or write (a tool's data folder) makes
		// git give up half way, and the next try then fails for another reason.
		// Open every directory first.
		makeWritable(w.Path)
		if _, err := gitOut(ctx, w.Project, "worktree", "remove", w.Path); err != nil {
			if unlocked, uErr := d.unlockStaleInitLock(ctx, w.Project, w.Path, w.ID, now); uErr != nil {
				return uErr
			} else if unlocked {
				if _, remErr := gitOut(ctx, w.Project, "worktree", "remove", w.Path); remErr != nil {
					return remErr
				}
			} else if isBrokenIndexError(err) {
				// A fallback is safe only if a fresh status still proves the tree clean.
				dirty, checkErr := cleanupHoldsWork(ctx, w.Path)
				if checkErr != nil || dirty {
					return err
				}
				if err := d.removeWorktreePlain(ctx, w.Project, w.Path, w.ID, now); err != nil {
					return err
				}
			} else {
				return err
			}
		}
	}
	if !missing && w.Harness == "claude" {
		if err := claudetrust.Remove(w.Path); err != nil && d.log != nil {
			d.Logf("worker.worktree_cleanup path=%q trust_error=%v", w.Path, err)
		}
	}
	if !missing && d.log != nil {
		if leftoverRef != "" {
			d.Logf("worker.worktree_cleanup path=%q branch=%q reason=%s ref=%s commit=%s freed=%d", w.Path, w.Branch, reason, leftoverRef, shortCommit(leftoverSHA), size)
		} else {
			d.Logf("worker.worktree_cleanup path=%q branch=%q reason=%s freed=%d", w.Path, w.Branch, reason, size)
		}
	}
	if d.st != nil {
		if _, err := d.st.db.Exec(`DELETE FROM cleanup_worktrees WHERE worker_id=? AND ended_at=?`, w.ID, w.EndedAt.UnixNano()); err != nil {
			return err
		}
	}
	return nil
}

// cleanupProcessCWDs finds processes using a worker folder without holding locks.
func (d *Daemon) cleanupProcessCWDs() ([]string, error) {
	if d.cfg.testCleanupProcessCWDs != nil {
		return d.cfg.testCleanupProcessCWDs()
	}
	pids := processList()
	if len(pids) == 0 {
		return nil, errors.New("cannot list processes")
	}
	paths := processCWDs(pids)
	// An unavailable cwd reader must not make every worktree look unused.
	if paths[os.Getpid()] == "" {
		return nil, errors.New("cannot inspect process working directories")
	}
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		out = append(out, path)
	}
	return out, nil
}

// cleanupHoldsWork keeps tracked changes, non-ignored untracked files, and
// submodules with uncommitted changes.
func cleanupHoldsWork(ctx context.Context, dir string) (bool, error) {
	tracked, err := gitOut(ctx, dir, "status", "--porcelain=v1", "--untracked-files=no")
	if err != nil || tracked != "" {
		return tracked != "", err
	}
	others, err := gitOut(ctx, dir, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil || others != "" {
		return others != "", err
	}
	// Parent `status --untracked-files=no` hides untracked files inside
	// submodules; inspect any initialized submodule directly.
	headLinks, err := gitlinksInTree(ctx, dir, "HEAD")
	if err != nil {
		return true, err
	}
	for path, headSHA := range headLinks {
		subDir := filepath.Join(dir, filepath.FromSlash(path))
		if _, err := os.Stat(filepath.Join(subDir, ".git")); err != nil {
			continue
		}
		if subStatus, err := gitOut(ctx, subDir, "status", "--porcelain=v1", "--untracked-files=all"); err != nil || subStatus != "" {
			return true, err
		}
		if subHead, err := gitOut(ctx, subDir, "rev-parse", "--verify", "HEAD"); err != nil || subHead != headSHA {
			return true, err
		}
		if extra, err := gitOut(ctx, subDir, "rev-list", "--count", "--branches", "--not", headSHA); err != nil || strings.TrimSpace(extra) != "0" {
			return true, err
		}
	}
	// Git can silently skip an unreadable directory. Do not remove anything
	// unless every directory can be inspected, even when git reported clean.
	uncertain := false
	err = filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			uncertain = true
			return filepath.SkipAll
		}
		if entry.IsDir() {
			info, err := entry.Info()
			if err != nil || info.Mode().Perm()&0500 != 0500 {
				uncertain = true
				return filepath.SkipAll
			}
		}
		return nil
	})
	return uncertain, err
}

// isBrokenIndexError reports a git failure caused by a corrupt or unreadable
// worktree index file.
func isBrokenIndexError(err error) bool {
	var ge *workerGitError
	if !errors.As(err, &ge) {
		return false
	}
	msg := strings.ToLower(ge.stderr)
	for _, s := range []string{"index file corrupt", "index file smaller than expected", "bad index file", "unknown index entry format", "corrupt index"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

func (d *Daemon) unlockStaleInitLock(ctx context.Context, project, path, id string, now time.Time) (bool, error) {
	reason, locked := worktreeLockReason(ctx, project, path)
	if !locked || reason != "initializing" {
		return false, nil
	}
	lockFile := findWorktreeLockFile(ctx, project, path, id)
	if lockFile == "" {
		return false, nil
	}
	fi, err := os.Stat(lockFile)
	if err != nil || now.Sub(fi.ModTime()) < time.Hour {
		return false, nil
	}
	if _, err := gitOut(ctx, project, "worktree", "unlock", path); err != nil {
		return false, err
	}
	if d.log != nil {
		d.Logf("worker.worktree_cleanup path=%q unlocked_stale=initializing", path)
	}
	return true, nil
}

// removeWorktreePlain removes a worktree folder and prunes its metadata
// without running a git command that reads the index.
func (d *Daemon) removeWorktreePlain(ctx context.Context, project, path, id string, now time.Time) error {
	if reason, locked := worktreeLockReason(ctx, project, path); locked {
		unlocked, err := d.unlockStaleInitLock(ctx, project, path, id, now)
		if err != nil {
			return err
		}
		if !unlocked {
			return fmt.Errorf("worktree is locked: %s", reason)
		}
	}
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	_, err := gitOut(ctx, project, "worktree", "prune")
	return err
}

// worktreeLockReason reads the lock reason for targetPath from git worktree list.
func worktreeLockReason(ctx context.Context, project, targetPath string) (reason string, locked bool) {
	out, err := gitOut(ctx, project, "worktree", "list", "--porcelain")
	if err != nil {
		return "", false
	}
	targetClean := filepath.Clean(targetPath)
	targetReal, errReal := filepath.EvalSymlinks(targetClean)
	inTarget := false
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "worktree ") {
			wtPath := filepath.Clean(strings.TrimPrefix(line, "worktree "))
			inTarget = (wtPath == targetClean)
			if !inTarget && errReal == nil {
				if wtReal, errWt := filepath.EvalSymlinks(wtPath); errWt == nil && wtReal == targetReal {
					inTarget = true
				}
			}
			continue
		}
		if !inTarget {
			continue
		}
		if line == "" {
			inTarget = false
			continue
		}
		if line == "locked" {
			return "", true
		}
		if strings.HasPrefix(line, "locked ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "locked ")), true
		}
	}
	return "", false
}

// findWorktreeLockFile locates the lock file ($GIT_DIR/worktrees/<id>/locked) for a worktree.
func findWorktreeLockFile(ctx context.Context, project, wtPath, id string) string {
	if out, err := gitOut(ctx, wtPath, "rev-parse", "--git-path", "locked"); err == nil {
		p := strings.TrimSpace(out)
		if p != "" {
			if !filepath.IsAbs(p) {
				p = filepath.Join(wtPath, p)
			}
			return p
		}
	}
	if b, err := os.ReadFile(filepath.Join(wtPath, ".git")); err == nil {
		line := strings.TrimSpace(string(b))
		if strings.HasPrefix(line, "gitdir:") {
			gd := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
			if !filepath.IsAbs(gd) {
				gd = filepath.Join(wtPath, gd)
			}
			return filepath.Join(gd, "locked")
		}
	}
	if id != "" {
		if out, err := gitOut(ctx, project, "rev-parse", "--git-path", filepath.Join("worktrees", id, "locked")); err == nil {
			p := strings.TrimSpace(out)
			if p != "" {
				if !filepath.IsAbs(p) {
					p = filepath.Join(project, p)
				}
				return p
			}
		}
	}
	return ""
}

// cleanupDefaultBranch returns the project's default branch: the registered
// one, origin/HEAD, or a local main or master.
func cleanupDefaultBranch(ctx context.Context, dir, configured string) string {
	if configured != "" {
		return configured
	}
	if ref, err := gitOut(ctx, dir, "symbolic-ref", "-q", "refs/remotes/origin/HEAD"); err == nil && strings.HasPrefix(ref, "refs/remotes/origin/") {
		return strings.TrimPrefix(ref, "refs/remotes/origin/")
	}
	for _, name := range []string{"main", "master"} {
		if _, err := gitOut(ctx, dir, "show-ref", "--verify", "--quiet", "refs/heads/"+name); err == nil {
			return name
		}
	}
	return ""
}

// cleanupWantsProof reports whether cleanup may need a merged-elsewhere proof
// for a branch with no delivery change.
// cleanupSquashCommits bounds the delivery reconciliation squash search.
const cleanupSquashCommits = 200

// cleanupCherryMerged reports whether every commit of head that is not on ref
// is patch-equivalent to a commit on ref, which is what `git cherry` shows
// with a "-" line. A cherry-pick or a rebase leaves that shape.
func cleanupCherryMerged(ctx context.Context, dir, head, ref string) bool {
	out, err := gitOut(ctx, dir, "cherry", ref, head)
	if err != nil || strings.TrimSpace(out) == "" {
		return false
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if !strings.HasPrefix(line, "- ") {
			return false
		}
	}
	return true
}

// cleanupSquashCommit returns the commit on ref that squash-merged head, or ""
// when there is none. A squash merge has the shape of a commit on ref whose
// tree is what merging head into that commit's parent would produce, including
// a squash commit made by a pull request. Only the commits since the merge
// base, up to cleanupSquashCommits, are checked.
func cleanupSquashCommit(ctx context.Context, dir, head, ref string) string {
	base, err := gitOut(ctx, dir, "merge-base", head, ref)
	if err != nil || base == "" {
		return ""
	}
	found, _ := cleanupSquashCommitIn(ctx, dir, head, ref, []string{"--not", base}, nil)
	return found
}

// cleanupSquashCommitIn looks among the single-parent commits of ref that not
// hides for a commit whose tree equals the tree of merging head into that
// commit's parent. One rev-list lists the commit, its tree and its parent, so
// each candidate costs one merge-tree and no rev-parse. tested carries
// merge-tree results between refs of one call and may be nil. clean is false
// when a git command failed.
func cleanupSquashCommitIn(ctx context.Context, dir, head, ref string, not []string, tested map[string]bool) (found string, clean bool) {
	args := []string{"rev-list", "--format=%H %T %P", fmt.Sprintf("--max-count=%d", cleanupSquashCommits), ref}
	args = append(args, not...)
	commits, err := gitOut(ctx, dir, args...)
	if err != nil {
		return "", false
	}
	clean = true
	for _, line := range strings.Split(commits, "\n") {
		if ctx.Err() != nil {
			return "", false
		}
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "commit ") {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) != 3 {
			// A root commit or a merge commit is not a squash.
			continue
		}
		commit, tree, parent := parts[0], parts[1], parts[2]
		if matched, ok := tested[commit]; ok {
			if matched {
				return commit, clean
			}
			continue
		}
		merged, err := gitOut(ctx, dir, "merge-tree", "--write-tree", parent, head)
		if err != nil {
			// git exits 1 when the merge has conflicts. That is an answer
			// about these commits, not a failed check. Any other status, or
			// a canceled context, is unclean.
			if !cleanupMergeTreeConflict(err) {
				clean = false
			}
			continue
		}
		matched := merged != "" && merged == tree
		if tested != nil {
			tested[commit] = matched
		}
		if matched {
			return commit, clean
		}
	}
	if ctx.Err() != nil {
		return "", false
	}
	return "", clean
}

// cleanupMergeTreeConflict reports whether a merge-tree error is the exit
// status 1 that git uses for a merge with conflicts.
func cleanupMergeTreeConflict(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == 1
}

// observeLegacyWorktrees records unused managed worktrees whose worker records
// were already discarded so the same cleanup checks can be applied.
func (d *Daemon) observeLegacyWorktrees(ctx context.Context, project string, now time.Time) error {
	data, err := gitOut(ctx, project, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return err
	}
	d.qmu.Lock()
	defer d.qmu.Unlock()
	// Owner reads and reports take wmu: no store read or write runs under it.
	rows, err := d.st.workers()
	if err != nil {
		return err
	}
	active := make(map[string]bool)
	harnesses := make(map[string]string)
	branches := make(map[string]string)
	d.wmu.Lock()
	for id := range d.workers {
		active[id] = true
	}
	d.wmu.Unlock()
	for _, row := range rows {
		harnesses[row.ID] = row.Harness
		branches[row.ID] = row.Branch
		if row.EndedReason == "" {
			active[row.ID] = true
		}
	}
	var path, branch string
	record := func() error {
		id := filepath.Base(path)
		if !strings.HasPrefix(id, "w_") || !d.isWorktreePath(path, id) || active[id] {
			return nil
		}
		// The row names the worker's own branch, also when HEAD left it.
		actual := strings.TrimPrefix(branch, "refs/heads/")
		if !cleanupBranch(actual, id) {
			actual = branches[id]
		}
		if !cleanupBranch(actual, id) {
			actual = protocol.WorktreeBranch(id)
		}
		if d.startingBases[actual] > 0 {
			return nil
		}
		_, err := d.st.db.Exec(`INSERT INTO cleanup_worktrees(worker_id,project,path,branch,ended_at,harness) VALUES(?,?,?,?,?,?) ON CONFLICT(worker_id) DO NOTHING`, id, project, path, actual, now.UnixNano(), harnesses[id])
		return err
	}
	for _, line := range strings.Split(data, "\x00") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			path = strings.TrimPrefix(line, "worktree ")
		case strings.HasPrefix(line, "branch "):
			branch = strings.TrimPrefix(line, "branch ")
		case line == "":
			if path != "" {
				if err := record(); err != nil {
					return err
				}
			}
			path, branch = "", ""
		}
	}
	return nil
}
