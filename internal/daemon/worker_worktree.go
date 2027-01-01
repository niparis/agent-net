package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// Worker worktrees: creating one, keeping it at the end, and spotting ghosts.

// createWorktree makes the worker's own worktree of its project, on a new
// branch, in a folder the daemon manages (not in the user's checkout). The
// worker then runs in it.
func (d *Daemon) createWorktree(ctx context.Context, w *worker, requestedBase ...string) error {
	main := w.path
	// The base lookup and its fetch of origin are the start's git_fetch phase.
	fetchBegan := time.Now()
	// A config.lock git left behind blocks `git worktree add` and the branch
	// upstream write that follows it.
	d.removeStaleConfigLock(main)
	ref := "HEAD"
	requested := len(requestedBase) > 0 && requestedBase[0] != ""
	requestedName := ""
	if requested {
		name := requestedBase[0]
		requestedName = name
		if strings.HasPrefix(name, "-") {
			return fmt.Errorf("invalid base branch %q", name)
		}
		if _, err := gitOut(ctx, main, "check-ref-format", "--branch", name); err != nil {
			return fmt.Errorf("invalid base branch %q: %w", name, err)
		}
		ref = "refs/heads/" + name
	}
	base, err := gitOut(ctx, main, "rev-parse", "--verify", ref+"^{commit}")
	remoteBase := false
	if err != nil {
		if ref != "HEAD" {
			localErr := err
			base, remoteBase, err = d.fetchRequestedRemoteBase(ctx, main, requestedBase[0])
			if err != nil {
				return err
			}
			if !remoteBase {
				return &baseBranchError{name: requestedBase[0], missing: true, err: localErr}
			}
		} else {
			if isGitWorktree(ctx, main) {
				return errors.New("cannot make a worktree: this repository has no commit on HEAD: pass a base branch or check out a branch")
			}
			return fmt.Errorf("cannot make a worktree: %s is not a git repository with a commit (%v)", main, err)
		}
	}
	if !remoteBase {
		base, w.baseNote = d.workerStartBase(ctx, main, requestedName, base)
	}
	w.gitFetchMS = time.Since(fetchBegan).Milliseconds()
	dir := filepath.Join(d.cfg.StateDir, "worktrees", w.id)
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	branch := protocol.WorktreeBranchWithSettings(w.id, d.SettingsSnapshot())
	d.wmu.Lock()
	previousBase := w.base
	if w.branch != "" {
		branch = w.branch
	}
	d.wmu.Unlock()
	// A resumed worker's branch stays after its worktree folder is removed (a
	// disk cleanup). Make the worktree on that branch instead of failing on
	// -b, so the commits the branch holds are still there.
	reuse := false
	if _, err := gitOut(ctx, main, "rev-parse", "--verify", "refs/heads/"+branch+"^{commit}"); err == nil {
		reuse = true
	}
	args := []string{"worktree", "add", dir}
	if reuse {
		// A registration of the removed folder would block the add.
		if _, err := gitOut(ctx, main, "worktree", "prune"); err != nil {
			return fmt.Errorf("cannot make a worktree: git worktree prune: %w", err)
		}
		args = append(args, branch)
	} else {
		args = append(args, "-b", branch, base)
	}
	addBegan := time.Now()
	if _, err := gitOutWithContext(ctx, main, args...); err != nil {
		var gitErr *workerGitError
		if errors.As(err, &gitErr) {
			message := gitErr.stderr
			missingLFS := strings.Contains(message, "git-lfs: command not found")
			if len(message) > 200 {
				message = message[len(message)-200:]
			}
			if missingLFS {
				return fmt.Errorf("cannot make a worktree: git-lfs is missing on this machine: %s: %w", message, gitErr.err)
			}
			return fmt.Errorf("cannot make a worktree: git worktree add: %s: %w", message, gitErr.err)
		}
		return fmt.Errorf("cannot make a worktree: %w", err)
	}
	w.worktreeMS = time.Since(addBegan).Milliseconds()
	if reuse && w.baseNote != "" {
		if head, err := gitOut(ctx, dir, "rev-parse", "HEAD"); err == nil {
			w.baseNote = strings.ReplaceAll(w.baseNote, base, head)
		}
	}
	if err := setWorktreeUpstream(ctx, main, branch); err != nil {
		d.Logf("worker %s: branch upstream: %v", w.id, err) // the worker can still push with an explicit branch
	}
	if err := d.copyWorktreeSkills(ctx, main, dir); err != nil {
		_, _ = gitOut(ctx, main, "worktree", "remove", "--force", dir)
		return err
	}
	d.wmu.Lock()
	w.mainPath, w.path, w.worktree, w.branch = main, dir, dir, branch
	if !reuse || previousBase == "" {
		w.base = base
	}
	d.wmu.Unlock()
	return nil
}

// baseBranchError is a failed lookup of the base branch a worker starts from.
// missing is set only when git reported the ref as missing. Any other failure,
// such as a fetch that was killed, keeps git's reason instead.
type baseBranchError struct {
	name    string
	remote  string
	missing bool
	err     error
}

func (e *baseBranchError) Error() string {
	if e.missing {
		if e.remote != "" {
			return fmt.Sprintf("base branch %q does not exist locally or on %s: %v", e.name, e.remote, e.err)
		}
		return fmt.Sprintf("base branch %q does not exist locally: %v", e.name, e.err)
	}
	return fmt.Sprintf("base branch %q: %v", e.name, e.err)
}

func (e *baseBranchError) Unwrap() error { return e.err }

// fetchRequestedRemoteBase runs only after the local branch lookup failed.
// A configured remote prefix selects that remote. Other names use origin.
func (d *Daemon) fetchRequestedRemoteBase(ctx context.Context, repo, name string) (string, bool, error) {
	remotes, err := gitOut(ctx, repo, "remote")
	if err != nil || remotes == "" {
		return "", false, nil
	}
	remoteNames := strings.Split(remotes, "\n")
	// Remote names may contain slashes, so prefer the longest configured name.
	slices.SortFunc(remoteNames, func(a, b string) int { return len(b) - len(a) })
	var remote string
	branch := name
	for _, candidate := range remoteNames {
		if suffix, ok := strings.CutPrefix(name, candidate+"/"); ok && suffix != "" {
			remote, branch = candidate, suffix
			break
		}
	}
	if remote == "" {
		if !slices.Contains(remoteNames, "origin") {
			return "", false, nil
		}
		remote = "origin"
	}
	remoteRef := "refs/remotes/" + remote + "/" + branch
	fctx, cancel := context.WithTimeout(ctx, worktreeFetchTimeout)
	_, fetchErr := gitOutWithContext(fctx, repo, "fetch", "--quiet", "--no-tags", remote, "+refs/heads/"+branch+":"+remoteRef)
	cancel()
	if fetchErr != nil {
		return d.baseAfterFailedFetch(ctx, repo, name, remote, remoteRef, fetchErr)
	}
	base, err := gitOut(ctx, repo, "rev-parse", "--verify", remoteRef+"^{commit}")
	if err != nil {
		return "", true, &baseBranchError{name: name, err: fmt.Errorf("cannot read %s after the fetch: %w", remoteRef, err)}
	}
	return base, true, nil
}

// baseAfterFailedFetch decides a base after its fetch failed. A remote branch
// that git reports as gone is missing. Any other failure, such as a killed or
// timed-out fetch under load, falls back to the remote-tracking ref that an
// earlier fetch left, and the log says so. Without that ref the start fails
// and names the fetch.
func (d *Daemon) baseAfterFailedFetch(ctx context.Context, repo, name, remote, remoteRef string, fetchErr error) (string, bool, error) {
	var gitErr *workerGitError
	if errors.As(fetchErr, &gitErr) && strings.Contains(gitErr.stderr, "couldn't find remote ref") {
		return "", true, &baseBranchError{name: name, remote: remote, missing: true, err: fetchErr}
	}
	if base, err := gitOut(ctx, repo, "rev-parse", "--verify", remoteRef+"^{commit}"); err == nil {
		if d.log != nil {
			d.log.Printf("worktree base: starting from local %s %s, the fetch failed: %v in %s", name, shortCommit(base), fetchErr, repo)
		}
		return base, true, nil
	}
	return "", true, &baseBranchError{name: name, err: fmt.Errorf("fetch of %s failed: %w", name, fetchErr)}
}

// staleConfigLockAge is how long an empty .git/config.lock must sit before the
// daemon treats it as left behind. git holds the lock for milliseconds.
const staleConfigLockAge = 10 * time.Second

// removeStaleConfigLock removes an empty shared-repository config.lock that
// git left behind, which blocks worktree creation and branch config writes. A
// lock that holds content or is younger than staleConfigLockAge may belong to
// a running git process and is left alone.
func (d *Daemon) removeStaleConfigLock(main string) {
	path := filepath.Join(main, ".git", "config.lock")
	info, err := os.Stat(path)
	if err != nil || info.Size() != 0 || time.Since(info.ModTime()) <= staleConfigLockAge {
		return
	}
	if err := os.Remove(path); err == nil {
		d.Logf("worker.git stale config.lock removed path=%s", path)
	}
}

// finishWorktree keeps ended worktrees until the next cleanup check.
func (d *Daemon) finishWorktree(w *worker) {
	d.wmu.Lock()
	dir, branch := w.worktree, w.branch
	d.wmu.Unlock()
	if dir == "" {
		return
	}
	if d.isOwnerWorktree(dir) {
		d.Logf("worker.worktree kept owner path=%s", dir)
		return
	}
	d.Logf("worker.worktree kept worker=%s path=%s branch=%s", w.id, dir, branch)
}

// worktreesDir is the folder where this daemon creates the git worktrees of
// its workers, as a cleaned absolute path.
func (d *Daemon) worktreesDir() string {
	root, err := filepath.Abs(filepath.Join(d.cfg.StateDir, "worktrees"))
	if err != nil {
		return ""
	}
	return root
}

// dropWorktreeSessions closes the plugin connections of live sessions that
// work inside the worktrees folder and are not a worker's own. They are ghosts
// of workers that a user's own service registered before the hello refused
// them. Closing the connection takes the session offline.
func (d *Daemon) dropWorktreeSessions() {
	var drop []*localConn
	d.mu.Lock()
	for _, ls := range d.sessions {
		if ls.conn != nil && !ls.owned && ls.info.Worker == nil && d.inWorktreesDir(ls.info.Cwd) {
			drop = append(drop, ls.conn)
		}
	}
	d.mu.Unlock()
	for _, c := range drop {
		c.close()
	}
}

// inWorktreesDir tells whether cwd is inside the folder where this daemon
// creates the git worktrees of its workers. It compares cleaned absolute paths
// and works for a folder that no longer exists.
func (d *Daemon) inWorktreesDir(cwd string) bool {
	root := d.worktreesDir()
	if cwd == "" || root == "" {
		return false
	}
	p, err := filepath.Abs(cwd)
	if err != nil {
		return false
	}
	return p == root || strings.HasPrefix(p, root+string(filepath.Separator))
}
