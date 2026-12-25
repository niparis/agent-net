package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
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
		defaultBranch := cleanupDefaultBranch(ctx, p.Path, p.DefaultBranch)
		// Refresh the project's default branch once, before any row work and
		// outside every cleanup lock.
		remoteRef := ""
		if len(rows) > 0 && defaultBranch != "" {
			fetch := d.cfg.testCleanupFetch
			if fetch == nil {
				fetch = cleanupFetchDefault
			}
			remoteRef = fetch(ctx, p.Path, defaultBranch)
		}
		// Resolve the default refs once for the whole project, with no cleanup
		// lock held. Every row then keys the proof cache by the same commit IDs,
		// and refs that point at one commit are checked once.
		defaultRefSHA, remoteRefSHA := "", ""
		if defaultBranch != "" {
			defaultRefSHA = cleanupRefSHA(ctx, p.Path, "refs/heads/"+defaultBranch)
			if remoteRef != "" {
				remoteRefSHA = cleanupRefSHA(ctx, p.Path, remoteRef)
			}
		}
		ready := make([]cleanupWorktree, 0, len(rows))
		for _, row := range rows {
			if ctx.Err() != nil {
				return
			}
			row.DefaultBranch = defaultBranch
			row.RemoteDefaultRef = remoteRef
			row.DefaultRefSHA = defaultRefSHA
			row.RemoteRefSHA = remoteRefSHA
			row.proofCache = &d.cleanupProofCache
			if err := d.cleanupChange(ctx, p.Name, &row); err != nil {
				if d.log != nil {
					d.Logf("worker.worktree_cleanup path=%q change_error=%v", row.Path, err)
				}
				continue
			}
			ready = append(ready, row)
		}
		for i := range ready {
			if ctx.Err() != nil {
				return
			}
			if err := cleanupPrepareProof(ctx, &ready[i]); err != nil {
				if d.log != nil {
					d.Logf("worker.worktree_cleanup path=%q prepare_error=%v", ready[i].Path, err)
				}
				continue
			}
			if err := d.cleanupWorktree(ctx, ready[i], now); err != nil && d.log != nil {
				if d.shouldLogWorktreeError(ready[i].Path, err.Error(), now) {
					d.Logf("worker.worktree_cleanup path=%q error=%v", ready[i].Path, err)
				}
			}
		}
	}
}

type worktreeErrKey struct {
	path, err string
}

type cleanupWorktree struct {
	ID, Project, Path, Branch, Harness, DefaultBranch string
	EndedAt, ChangeEndedAt, DirtyLoggedAt             time.Time
	ChangeState, ChangeBranch, MergedCommit           string
	// ChangeHead is the branch head the change recorded. A merged change says
	// nothing about commits made after it.
	ChangeHead string
	// RemoteDefaultRef is the fetched origin/<default> ref for the project,
	// resolved once per cleanup pass outside the cleanup locks.
	RemoteDefaultRef string
	// MergedReason and MergedHead are the merged-elsewhere proof computed
	// outside the cleanup locks. Cleanup uses the proof only when the branch
	// head still equals MergedHead.
	MergedReason, MergedHead string
	// DefaultRefSHA and RemoteRefSHA are the commits the project's default refs
	// held when the pass started. cleanupProjects resolves them once per
	// project, outside the cleanup locks.
	DefaultRefSHA, RemoteRefSHA string
	// proofCache is the daemon's cache across passes. A nil cache proves every
	// branch afresh, which is what a direct call does.
	proofCache *cleanupProofCache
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

// cleanupClaim reads the state that decides whether a worktree may go, under
// the admission lock and with no git command. It is false when a
// worker of that ID runs, a start uses the branch or may still come for it, or
// the row changed.
// With claim set it also marks the worker as being cleaned up, so a resume
// waits for the next pass instead of using a worktree that is going away.
func (d *Daemon) cleanupClaim(w cleanupWorktree, claim bool) (bool, error) {
	d.qmu.Lock()
	defer d.qmu.Unlock()
	if d.startingBases[w.Branch] > 0 {
		return false, nil
	}
	// Owner reads and reports take wmu, so the store is read before it. A
	// resume may slip in between: the caller reads the state again, with the
	// claim held, before it removes anything.
	if d.st != nil {
		var active int
		if err := d.st.db.QueryRow(`SELECT count(*) FROM workers WHERE id=? AND ended_reason=''`, w.ID).Scan(&active); err != nil {
			return false, err
		}
		if active != 0 {
			return false, nil
		}
		var current int
		if err := d.st.db.QueryRow(`SELECT count(*) FROM cleanup_worktrees WHERE worker_id=? AND project=? AND path=? AND branch=? AND ended_at=? AND held_until<=?`, w.ID, w.Project, w.Path, w.Branch, w.EndedAt.UnixNano(), time.Now().UnixNano()).Scan(&current); err != nil {
			return false, err
		}
		if current == 0 {
			return false, nil
		}
	}
	if d.isOwnerWorktree(w.Path) {
		return false, nil
	}
	d.wmu.Lock()
	defer d.wmu.Unlock()
	if _, ok := d.workers[w.ID]; ok {
		return false, nil
	}
	if claim && d.cleaningWorkers[w.ID] {
		return false, nil
	}
	if claim {
		if d.cleaningWorkers == nil {
			d.cleaningWorkers = make(map[string]bool)
		}
		d.cleaningWorkers[w.ID] = true
	}
	return true, nil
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

// cleanupWorktree never removes a worktree with uncommitted files or a branch
// containing commits absent from the project default branch.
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
	if ok, err := d.cleanupClaim(w, true); err != nil || !ok {
		return err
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
	for _, field := range strings.Split(worktrees, "\x00") {
		if field == "branch "+branchRef {
			checkedOutCount++
		}
	}
	if (missing && checkedOutCount != 0) || (!missing && checkedOutCount != 1) {
		return nil
	}
	if !missing {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		checkedOut, err := gitOut(ctx, w.Path, "symbolic-ref", "-q", "HEAD")
		if err != nil || checkedOut != branchRef {
			return nil
		}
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
	if !found {
		if missing && d.st != nil {
			_, err = d.st.db.Exec(`DELETE FROM cleanup_worktrees WHERE worker_id=? AND ended_at=?`, w.ID, w.EndedAt.UnixNano())
			return err
		}
		return nil
	}
	head, err := gitOut(ctx, w.Project, "rev-parse", "--verify", branchRef+"^{commit}")
	if err != nil {
		return err
	}
	sameBranch := w.ChangeBranch == "" || w.ChangeBranch == w.Branch
	mergedChange := w.ChangeState == protocol.ChangeMerged || w.ChangeState == protocol.ChangeDone
	brokenIndex := false
	var indexErr error
	if !missing {
		// A clean hand-back leaves its untracked files in the worktree when the
		// branch head is the head the change recorded, or when the change moved
		// to a newer branch and merged. They are not work that needs saving, so
		// they do not keep a merged worktree for ever. A tracked change always
		// holds it, and so does an untracked file after the current branch
		// moved past the recorded head.
		untrackedIsWork := !(mergedChange && (!sameBranch || head == w.ChangeHead))
		dirty, err := cleanupHoldsWork(ctx, w.Path, untrackedIsWork)
		if err != nil {
			if !isBrokenIndexError(err) {
				return err
			}
			brokenIndex, indexErr = true, err
		} else if dirty {
			if d.log != nil && (w.DirtyLoggedAt.IsZero() || now.Sub(w.DirtyLoggedAt) >= 24*time.Hour) {
				d.Logf("worker.worktree_cleanup path=%q dirty=true", w.Path)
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
	defaultBranch := w.DefaultBranch
	if defaultBranch == "" {
		defaultBranch = cleanupDefaultBranch(ctx, w.Project, "")
	}
	defaultRef := "refs/heads/" + defaultBranch
	if defaultBranch == "" || defaultRef == branchRef {
		return nil
	}
	if _, err := gitOut(ctx, w.Project, "show-ref", "--verify", "--quiet", defaultRef); err != nil {
		return nil
	}
	unique, err := gitOut(ctx, w.Project, "rev-list", "--max-count=1", head, "--not", defaultRef)
	if err != nil {
		return err
	}
	// A merged or closed (stopped) change frees its folder and branch. A branch
	// with no change is freed only when it is already on the default branch. A
	// folder is never freed on a timer.
	reason := "merged"
	if w.ChangeState != "" {
		switch w.ChangeState {
		case protocol.ChangeMerged, protocol.ChangeDone:
			if w.MergedCommit == "" || w.ChangeEndedAt.IsZero() {
				return nil
			}
			// A squash lands on the default branch as one normal commit, so
			// this ancestry check covers both a merge and a squash. A pull
			// request merges on the remote, and the local default branch may
			// never be pulled, so the remote ref counts too.
			defaults := cleanupDefaultRefs(ctx, w.Project, defaultRef, w.RemoteDefaultRef)
			if !cleanupOnAny(ctx, w.Project, w.MergedCommit, defaults) {
				return nil
			}
			// On the change's current branch, commits made after the recorded
			// head are work nobody merged. When the change moved to a newer
			// branch, the recorded head belongs to that branch.
			if sameBranch && w.ChangeHead != "" && w.ChangeHead != head && !cleanupOnAny(ctx, w.Project, head, defaults) {
				return nil
			}
		case protocol.ChangeStopped:
			if w.ChangeEndedAt.IsZero() {
				return nil
			}
			reason = "closed"
		default:
			return nil
		}
	} else if unique != "" {
		// The merged-elsewhere proof was computed outside the cleanup locks.
		// Use it only for the branch head it was made for; a branch that moved
		// waits for the next pass.
		if w.MergedHead == "" || head != w.MergedHead || w.MergedReason == "" {
			return nil
		}
		reason = w.MergedReason
	}
	if brokenIndex && !mergedChange && w.ChangeState != protocol.ChangeStopped {
		return indexErr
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
	// The git reads above ran with no lock. Read the state again before the
	// first removal: a worker may have been registered or a start queued.
	if ok, err := d.cleanupClaim(w, false); err != nil || !ok {
		return err
	}
	if !missing {
		// A directory that nobody may read or write (a tool's data folder) makes
		// git give up half way, and the next try then fails for another reason.
		// Open every directory first.
		makeWritable(w.Path)
		if brokenIndex {
			if err := d.removeWorktreePlain(ctx, w.Project, w.Path, w.ID, now); err != nil {
				return err
			}
		} else if _, err := gitOut(ctx, w.Project, "worktree", "remove", "--force", w.Path); err != nil {
			if isBrokenIndexError(err) {
				if pErr := d.removeWorktreePlain(ctx, w.Project, w.Path, w.ID, now); pErr != nil {
					return pErr
				}
			} else if unlocked, uErr := d.unlockStaleInitLock(ctx, w.Project, w.Path, w.ID, now); uErr != nil {
				return uErr
			} else if unlocked {
				if _, remErr := gitOut(ctx, w.Project, "worktree", "remove", "--force", w.Path); remErr != nil {
					return remErr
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
		d.Logf("worker.worktree_cleanup path=%q branch=%q reason=%s freed=%d", w.Path, w.Branch, reason, size)
	}
	// A start may have taken this branch as its base while the worktree went.
	if ok, err := d.cleanupClaim(w, false); err != nil || !ok {
		return err
	}
	if _, err := gitOut(ctx, w.Project, "update-ref", "-d", branchRef, head); err != nil {
		return err
	}
	if d.st != nil {
		if _, err := d.st.db.Exec(`DELETE FROM cleanup_worktrees WHERE worker_id=? AND ended_at=?`, w.ID, w.EndedAt.UnixNano()); err != nil {
			return err
		}
	}
	return nil
}

// cleanupDefaultRefs lists the refs that count as the project's default branch:
// the local branch, and origin's tracking ref. The tracking ref is the one this
// pass fetched, or the last one fetched when the fetch failed; either way it
// only holds commits that were on the remote.
func cleanupDefaultRefs(ctx context.Context, project, localRef, fetchedRef string) []string {
	refs := []string{localRef}
	if fetchedRef == "" {
		fetchedRef = "refs/remotes/origin/" + strings.TrimPrefix(localRef, "refs/heads/")
		if _, err := gitOut(ctx, project, "show-ref", "--verify", "--quiet", fetchedRef); err != nil {
			return refs
		}
	}
	return append(refs, fetchedRef)
}

// cleanupOnAny reports whether commit is an ancestor of one of refs.
func cleanupOnAny(ctx context.Context, project, commit string, refs []string) bool {
	for _, ref := range refs {
		if _, err := gitOut(ctx, project, "merge-base", "--is-ancestor", commit, ref); err == nil {
			return true
		}
	}
	return false
}

// cleanupHoldsWork reports whether a worktree has work that exists nowhere
// else: a tracked change, or, when untrackedIsWork is set, an untracked file
// the worker-end commit would have saved. Untracked files that commit leaves
// out on purpose (the empty files the OS sandbox mounts, the runtime files a
// harness keeps in its folder, compiled binaries, files over 5 MB) are not
// work, and they must not keep a finished worker's folder for ever.
func cleanupHoldsWork(ctx context.Context, dir string, untrackedIsWork bool) (bool, error) {
	tracked, err := gitOut(ctx, dir, "status", "--porcelain=v1", "--untracked-files=no")
	if err != nil || tracked != "" {
		return tracked != "", err
	}
	if !untrackedIsWork {
		return false, nil
	}
	others, err := gitOut(ctx, dir, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return false, err
	}
	for _, path := range strings.Split(others, "\x00") {
		if path == "" {
			continue
		}
		info, err := os.Lstat(filepath.Join(dir, path))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if notWorkerWork(dir, worktreeChange{path: path, untracked: true}) {
			continue
		}
		skipped, err := workerLeftoverSkipped(dir, path, info)
		if err != nil {
			return false, err
		}
		if !skipped {
			return true, nil
		}
	}
	return false, nil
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
func cleanupWantsProof(w *cleanupWorktree) bool {
	return w.DefaultBranch != "" && w.ChangeState == ""
}

// cleanupPrepareProof records, outside the cleanup locks, whether a branch
// with no delivery change is already on a default ref through a remote merge,
// a cherry-pick or a squash. MergedHead is set even when no proof is found, so
// cleanupWorktree knows the check was made for that head.
func cleanupPrepareProof(ctx context.Context, w *cleanupWorktree) error {
	if !cleanupWantsProof(w) {
		return nil
	}
	branchRef := "refs/heads/" + w.Branch
	defaultRef := "refs/heads/" + w.DefaultBranch
	if defaultRef == branchRef {
		return nil
	}
	defaultSHA := w.DefaultRefSHA
	if defaultSHA == "" {
		defaultSHA = cleanupRefSHA(ctx, w.Project, defaultRef)
	}
	if defaultSHA == "" {
		return nil
	}
	head, err := gitOut(ctx, w.Project, "rev-parse", "--verify", branchRef+"^{commit}")
	if err != nil {
		return nil
	}
	unique, err := gitOut(ctx, w.Project, "rev-list", "--max-count=1", head, "--not", defaultRef)
	if err != nil {
		return err
	}
	if unique == "" {
		// cleanupWorktree sees the local ancestry itself.
		return nil
	}
	refs := []cleanupProofRef{{ref: defaultRef, sha: defaultSHA}}
	if w.RemoteDefaultRef != "" {
		remoteSHA := w.RemoteRefSHA
		if remoteSHA == "" {
			remoteSHA = cleanupRefSHA(ctx, w.Project, w.RemoteDefaultRef)
		}
		// main and origin/main often point at the same commit, and a check of
		// one is the check of the other. Keep the local ref, which names the
		// merge reason "merged" rather than "merged-remote".
		if remoteSHA != "" && remoteSHA != defaultSHA {
			refs = append(refs, cleanupProofRef{ref: w.RemoteDefaultRef, sha: remoteSHA, remote: true})
		}
	}
	w.MergedHead = head
	w.MergedReason = cleanupMergedElsewhereProof(ctx, w.proofCache, w.Project, head, refs)
	return nil
}

// cleanupRefSHA returns the commit a ref points at, or "" when it cannot be
// read.
func cleanupRefSHA(ctx context.Context, dir, ref string) string {
	sha, err := gitOut(ctx, dir, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return ""
	}
	return sha
}

// cleanupFetchTimeout bounds the fetch that looks for a merge on the remote.
// Cleanup keeps the refs it has when the fetch fails.
const cleanupFetchTimeout = 10 * time.Second

// cleanupSquashCommits is how far back on the default branch cleanup looks for
// a squash merge. Each commit costs one merge-tree call.
const cleanupSquashCommits = 200

// cleanupFetchDefault refreshes origin/<default> before cleanup judges a branch
// that no delivery change describes. It returns the remote-tracking ref, or ""
// when the repository has no origin, the fetch fails, or the ref is absent.
func cleanupFetchDefault(ctx context.Context, dir, defaultBranch string) string {
	remoteRef := "refs/remotes/origin/" + defaultBranch
	if _, err := gitOut(ctx, dir, "remote", "get-url", "origin"); err != nil {
		return ""
	}
	fetchCtx, cancel := context.WithTimeout(ctx, cleanupFetchTimeout)
	defer cancel()
	refspec := "+refs/heads/" + defaultBranch + ":" + remoteRef
	if _, err := gitOut(fetchCtx, dir, "fetch", "--quiet", "--no-tags", "origin", refspec); err != nil {
		return ""
	}
	if _, err := gitOut(ctx, dir, "show-ref", "--verify", "--quiet", remoteRef); err != nil {
		return ""
	}
	return remoteRef
}

// cleanupProofRef is a default ref and the commit it held when the pass began.
// remote picks the merge reason for a tracking ref.
type cleanupProofRef struct {
	ref, sha string
	remote   bool
}

// cleanupProofCache keeps the merged-elsewhere proof between cleanup passes.
// It works at its zero value, and its lock is never held across a git or
// database call. Entries are keyed by the commits involved, so a ref that has
// not moved is never questioned again, and a ref that moved forward is only
// asked about its new commits.
type cleanupProofCache struct {
	mu      sync.Mutex
	entries map[cleanupProofKey]cleanupProofEntry
	scans   map[cleanupSquashKey]cleanupSquashScan
}

// cleanupProofCacheMax bounds both maps. The whole cache is dropped when one
// fills, which costs one pass and never grows without a bound.
const cleanupProofCacheMax = 4096

type cleanupProofKey struct {
	dir, head, refSHA string
}

type cleanupProofEntry struct {
	ancestorSet, ancestor bool
	cherrySet, cherry     bool
	squashSet             bool
	squash                string
}

// cleanupSquashKey names one branch head in one repository. The refs of a
// project share the scan, because the check is about head and the commits
// between two ref commits, not about the ref's name.
type cleanupSquashKey struct {
	dir, head string
}

// cleanupSquashScan remembers the commit a squash scan last saw for a head and
// the squash commit it found then.
type cleanupSquashScan struct {
	refSHA, found string
}

func (c *cleanupProofCache) lookup(key cleanupProofKey) (cleanupProofEntry, bool) {
	if c == nil {
		return cleanupProofEntry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	return entry, ok
}

func (c *cleanupProofCache) update(key cleanupProofKey, fn func(*cleanupProofEntry)) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[cleanupProofKey]cleanupProofEntry)
	}
	if _, ok := c.entries[key]; !ok && len(c.entries) >= cleanupProofCacheMax {
		c.entries = make(map[cleanupProofKey]cleanupProofEntry)
		c.scans = make(map[cleanupSquashKey]cleanupSquashScan)
	}
	entry := c.entries[key]
	fn(&entry)
	c.entries[key] = entry
}

func (c *cleanupProofCache) lookupScan(key cleanupSquashKey) (cleanupSquashScan, bool) {
	if c == nil {
		return cleanupSquashScan{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	scan, ok := c.scans[key]
	return scan, ok
}

func (c *cleanupProofCache) storeScan(key cleanupSquashKey, scan cleanupSquashScan) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.scans == nil {
		c.scans = make(map[cleanupSquashKey]cleanupSquashScan)
	}
	if _, ok := c.scans[key]; !ok && len(c.scans) >= cleanupProofCacheMax {
		c.entries = make(map[cleanupProofKey]cleanupProofEntry)
		c.scans = make(map[cleanupSquashKey]cleanupSquashScan)
	}
	c.scans[key] = scan
}

// cleanupMergedElsewhereProof proves that head is already on one of the
// default refs without being an ancestor of the local default branch. It
// returns the cleanup log reason, or "" when no proof is found. The refs are
// resolved and deduplicated by commit, and their order sets the priority of
// the proof. A nil cache proves every ref afresh.
func cleanupMergedElsewhereProof(ctx context.Context, cache *cleanupProofCache, dir, head string, refs []cleanupProofRef) string {
	for _, ref := range refs {
		if cleanupProofAncestor(ctx, cache, dir, head, ref) {
			if ref.remote {
				return "merged-remote"
			}
			return "merged"
		}
	}
	for _, ref := range refs {
		if cleanupProofCherry(ctx, cache, dir, head, ref) {
			return "merged-cherry"
		}
	}
	// A commit's tree and parent are the same whichever ref lists it, so a
	// commit tested for one ref is not tested again for the other.
	tested := make(map[string]bool)
	for _, ref := range refs {
		if cleanupProofSquash(ctx, cache, dir, head, ref, tested) != "" {
			return "merged-squash"
		}
	}
	return ""
}

func cleanupProofAncestor(ctx context.Context, cache *cleanupProofCache, dir, head string, ref cleanupProofRef) bool {
	key := cleanupProofKey{dir: dir, head: head, refSHA: ref.sha}
	if entry, ok := cache.lookup(key); ok && entry.ancestorSet {
		return entry.ancestor
	}
	ancestor := false
	if ctx.Err() == nil {
		_, err := gitOut(ctx, dir, "merge-base", "--is-ancestor", head, ref.ref)
		ancestor = err == nil
	}
	if ctx.Err() == nil && ref.sha != "" {
		cache.update(key, func(entry *cleanupProofEntry) { entry.ancestorSet, entry.ancestor = true, ancestor })
	}
	return ancestor
}

func cleanupProofCherry(ctx context.Context, cache *cleanupProofCache, dir, head string, ref cleanupProofRef) bool {
	key := cleanupProofKey{dir: dir, head: head, refSHA: ref.sha}
	if entry, ok := cache.lookup(key); ok && entry.cherrySet {
		return entry.cherry
	}
	if ctx.Err() != nil {
		return false
	}
	merged := cleanupCherryMerged(ctx, dir, head, ref.ref)
	if ctx.Err() != nil {
		return false
	}
	if ref.sha != "" {
		cache.update(key, func(entry *cleanupProofEntry) { entry.cherrySet, entry.cherry = true, merged })
	}
	return merged
}

func cleanupProofSquash(ctx context.Context, cache *cleanupProofCache, dir, head string, ref cleanupProofRef, tested map[string]bool) string {
	key := cleanupProofKey{dir: dir, head: head, refSHA: ref.sha}
	if entry, ok := cache.lookup(key); ok && entry.squashSet {
		return entry.squash
	}
	if ctx.Err() != nil {
		return ""
	}
	scanKey := cleanupSquashKey{dir: dir, head: head}
	previous, previousOK := cache.lookupScan(scanKey)
	forward := false
	if previousOK && ref.sha != "" && previous.refSHA != "" && previous.refSHA != ref.sha {
		if _, err := gitOut(ctx, dir, "merge-base", "--is-ancestor", previous.refSHA, ref.ref); err == nil {
			forward = true
			if previous.found != "" {
				// The squash commit the last scan found is still on the ref.
				if ref.sha != "" {
					cache.update(key, func(entry *cleanupProofEntry) { entry.squashSet, entry.squash = true, previous.found })
				}
				cache.storeScan(scanKey, cleanupSquashScan{refSHA: ref.sha, found: previous.found})
				return previous.found
			}
		}
	}
	var not []string
	if forward {
		// The ref moved forward, so only the commits after the last scan are
		// new. Commits reachable from head cannot be a squash of head.
		not = []string{"--not", previous.refSHA, head}
	} else {
		base, err := gitOut(ctx, dir, "merge-base", head, ref.ref)
		if err != nil || base == "" {
			return ""
		}
		not = []string{"--not", base}
	}
	found, clean := cleanupSquashCommitIn(ctx, dir, head, ref.ref, not, tested)
	if !clean || ref.sha == "" {
		return found
	}
	cache.update(key, func(entry *cleanupProofEntry) { entry.squashSet, entry.squash = true, found })
	cache.storeScan(scanKey, cleanupSquashScan{refSHA: ref.sha, found: found})
	return found
}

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
// when a git command failed, so a caller keeps the result out of its cache.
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
			// about these commits, not a failed check, so the cache may keep
			// it. Any other status, or a canceled context, is unclean.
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

// cleanupChange finds every change that has used the branch. Multiple matches
// are kept until all references can be resolved safely.
func (d *Daemon) cleanupChange(ctx context.Context, project string, w *cleanupWorktree) error {
	q := protocol.ChangeListRequest{Project: project, Branch: w.Branch, State: protocol.ChangeListAny, Limit: 100}
	var page protocol.ChangeListResult
	if err := d.deliveryCall(ctx, protocol.FrameChangeList, q, &page); err != nil {
		return err
	}
	if page.Branch != w.Branch {
		return fmt.Errorf("gateway does not support branch lookup")
	}
	if page.Next != "" {
		w.ChangeState = protocol.ChangeOpen
		return nil
	}
	// A branch can carry several changes: a closed one and the one that merged,
	// or a continued worker's second round. While one is still open the
	// worktree is in use. When all are finished, the newest decides, and
	// cleanupWorktree checks the branch head against git before it removes
	// anything.
	var newest *protocol.Change
	for i := range page.Changes {
		c := &page.Changes[i].Change
		switch c.State {
		case protocol.ChangeMerged, protocol.ChangeDone, protocol.ChangeStopped:
		default:
			w.ChangeState = protocol.ChangeOpen
			return nil
		}
		if newest == nil || c.UpdatedAt >= newest.UpdatedAt {
			newest = c
		}
	}
	if newest != nil {
		w.ChangeState, w.ChangeBranch, w.MergedCommit, w.ChangeHead = newest.State, newest.Branch, newest.MergedCommit, newest.HeadCommit
		if newest.UpdatedAt != 0 {
			w.ChangeEndedAt = time.Unix(newest.UpdatedAt, 0)
		}
	}
	return nil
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
	d.wmu.Lock()
	for id := range d.workers {
		active[id] = true
	}
	d.wmu.Unlock()
	for _, row := range rows {
		harnesses[row.ID] = row.Harness
		if row.EndedReason == "" {
			active[row.ID] = true
		}
	}
	var path, branch string
	record := func() error {
		id := filepath.Base(path)
		actual, ok := strings.CutPrefix(branch, "refs/heads/")
		if !strings.HasPrefix(id, "w_") || !d.isWorktreePath(path, id) || !ok || !cleanupBranch(actual, id) || active[id] || d.startingBases[actual] > 0 {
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
