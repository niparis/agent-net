package daemon

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// deleteWorkerHarnessSession only accepts retained, ended worker records. A
// failed deletion leaves the record available to the next retention pass.
func (d *Daemon) deleteWorkerHarnessSession(ctx context.Context, r workerRow) error {
	if err := d.workerSessionRefusal(r); err != nil {
		return err
	}
	if r.NativeID == "" {
		return nil
	} // launch failed before a session existed
	cleaner, ok := d.launcherFor(r.Harness).(sessionCleaner)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return cleaner.deleteSession(ctx, d, r)
}

// removeWorkerFolder removes one worker's private folder. Go writes its module
// cache read-only, and a file can only be unlinked with write permission on the
// folder that holds it, so make each folder writable first. A walk does not
// follow symlinks, so nothing outside the folder is changed.
func removeWorkerFolder(dir string) error {
	_ = filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil || !e.IsDir() {
			return nil
		}
		info, err := e.Info()
		if err != nil || info.Mode().Perm()&0o200 != 0 {
			return nil
		}
		_ = os.Chmod(path, info.Mode().Perm()|0o200)
		return nil
	})
	// The removal reports the real reason, including a folder that could not
	// be made writable.
	return os.RemoveAll(dir)
}

// folderBytes counts the regular files under dir. Shared harness database free
// pages cannot be reported as reclaimed filesystem space.
func folderBytes(dir string) int64 {
	return matchingFileBytes(dir, func(string) bool { return true })
}

// matchingFileBytes adds up the size of the regular files under root whose name
// match accepts.
func matchingFileBytes(root string, match func(name string) bool) int64 {
	var size int64
	_ = filepath.WalkDir(root, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() && match(e.Name()) {
			if info, err := e.Info(); err == nil {
				size += info.Size()
			}
		}
		return nil
	})
	return size
}

func (d *Daemon) workerSessionRefusal(r workerRow) error {
	if r.ID == "" || filepath.Base(r.ID) != r.ID || r.ID == "." || r.ID == ".." {
		return workerSessionSafetyError("invalid worker ID")
	}
	if r.EndedReason == "" {
		return workerSessionSafetyError("worker is still live")
	}
	d.wmu.Lock()
	live := d.workers[r.ID] != nil
	d.wmu.Unlock()
	if live {
		return workerSessionSafetyError("worker is still registered as running")
	}
	if cleaner, ok := d.launcherFor(r.Harness).(sessionCleaner); ok {
		return cleaner.refuseCleanup(r)
	}
	return nil
}

// Safety refusals must never expire into permission to drop a live or invalid row.
type workerSessionSafetyError string

func (e workerSessionSafetyError) Error() string { return string(e) }

// This loop is started once by Daemon.Start, independently of gateway link-up
// and the worker health tick. No link path starts harness deletion.
func (d *Daemon) workerSessionCleanupLoop(ctx context.Context) {
	timer := time.NewTicker(d.workerSettings("").Cleanup)
	defer timer.Stop()
	for {
		d.cleanupWorkerSessions(ctx)
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}

// A bounded pass, also guarded against overlap. Move past the last attempted
// row so a backlog of failed deletions cannot starve later workers.
func (d *Daemon) cleanupWorkerSessions(ctx context.Context) {
	if !d.workerSessionCleanupRunning.CompareAndSwap(false, true) {
		return
	}
	defer d.workerSessionCleanupRunning.Store(false)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	rows, err := d.st.workers()
	if err != nil {
		return
	}
	start := 0
	for i, r := range rows {
		if r.ID == d.workerSessionCleanupCursor {
			start = i + 1
			break
		}
	}
	set := d.workerSettings("")
	attempted := 0
	for i := 0; i < len(rows) && attempted < 10 && ctx.Err() == nil; i++ {
		r := rows[(start+i)%len(rows)]
		if workerWorktreeRetained(&r) || r.EndedReason == "" || !r.Reported || r.StartedAt.Add(set.MaxAge).After(time.Now()) {
			continue
		}
		attempted++
		d.workerSessionCleanupCursor = r.ID
		if d.cleanupWorkerSessionRow(ctx, r) && r.Resumable {
			d.Logf("worker.cleaned worker=%s session=%s (ended more than %s ago)", r.ID, r.SessionID, set.MaxAge)
		}
	}
}

// Only this retention pass may authorize dropping a row after harness deletion.
func (d *Daemon) cleanupWorkerSessionRow(ctx context.Context, r workerRow) bool {
	if err := d.workerSessionRefusal(r); err != nil {
		d.Logf("worker.cleanup refused worker=%s harness=%s: %v", r.ID, r.Harness, err)
		return false
	}
	set := d.workerSettings("")
	if set.DeleteSessions == nil || *set.DeleteSessions {
		if err := d.deleteWorkerHarnessSession(ctx, r); err != nil {
			var safety workerSessionSafetyError
			if errors.As(err, &safety) {
				d.Logf("worker.cleanup refused worker=%s harness=%s: %v", r.ID, r.Harness, err)
				return false
			}
			reason := ""
			if !time.Now().Before(r.StartedAt.Add(set.MaxAge).Add(7 * 24 * time.Hour)) {
				reason = "retry_expired"
			}
			if reason == "" {
				d.Logf("worker.cleanup retry worker=%s harness=%s: %v", r.ID, r.Harness, err)
				return false
			}
			d.Logf("worker.session.delete_skipped worker=%s harness=%s session=%s reason=%s", r.ID, r.Harness, r.NativeID, reason)
		}
	}
	return d.dropWorkerRow(r)
}
