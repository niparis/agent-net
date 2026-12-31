package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/niparis/agent-net/internal/daemon/opencodeapi"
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
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	switch r.Harness {
	case "codex":
		// --force only accepts a UUID, so a thread name can never select an owner
		// session. Let Codex remove its own rollout and database entries.
		home := d.cfg.CodexHome
		if home == "" {
			home = os.Getenv("CODEX_HOME")
		}
		if home == "" {
			home = defaultCodexHome()
		}
		before := codexWorkerBytes(home, r.NativeID)
		bin, err := d.harnessBinary("codex")
		if err != nil {
			return &codexWorkerDeleteError{cause: err}
		}
		cmd := exec.CommandContext(ctx, bin, "delete", "--force", r.NativeID)
		cmd.Env = workerEnv(os.Environ(), map[string]string{"CODEX_HOME": home})
		var output bytes.Buffer
		captured := &limitedBuffer{b: &output}
		cmd.Stdout, cmd.Stderr = captured, captured
		if err := cmd.Run(); err != nil {
			text := strings.ToLower(output.String())
			if codexWorkerThreadNotFound(text, r.NativeID) {
				return nil
			}
			return &codexWorkerDeleteError{cause: err}
		}
		if d.log != nil {
			d.Logf("worker.session.deleted worker=%s harness=codex session=%s bytes_freed=%d", r.ID, r.NativeID, before-codexWorkerBytes(home, r.NativeID))
		}
	case "opencode":
		dir := filepath.Join(d.cfg.StateDir, "workers", r.ID)
		data := filepath.Join(dir, "data")
		if _, err := os.Stat(data); os.IsNotExist(err) {
			return nil
		} else if err != nil {
			return err
		}
		for _, path := range []string{dir, data, filepath.Join(dir, "state")} {
			info, err := os.Lstat(path)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return workerSessionSafetyError("invalid worker data directory: " + path)
			}
		}
		bin, err := d.harnessBinary("opencode")
		if err != nil {
			return err
		}
		port, err := d.workerFreePort()
		if err != nil {
			return err
		}
		password := "cleanup-" + uuid.NewString()
		cmd := exec.CommandContext(ctx, bin, "serve", "--hostname", "127.0.0.1", "--port", strconv.Itoa(port))
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Dir = dir
		cmd.Env = workerEnv(os.Environ(), map[string]string{"XDG_DATA_HOME": data, "XDG_STATE_HOME": filepath.Join(dir, "state"), "OPENCODE_SERVER_PASSWORD": password, "AGENT_NET_WORKER": "", "AGENT_NET_WORKER_SESSION_FILE": "", "AGENT_NET_SOCKET": filepath.Join(dir, "cleanup-disabled.sock")})
		if err := cmd.Start(); err != nil {
			return err
		}
		defer func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() }()
		base := "http://127.0.0.1:" + strconv.Itoa(port)
		identity := "cleanup:" + r.ID + ":" + strconv.Itoa(port)
		version := d.openCodeVersion()
		api := openCodeWorkerAPI(ctx, base, password)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		var routes opencodeapi.Routes
		for {
			if discovered, routeErr := d.discoverOpenCodeRoutes(ctx, base, password, version, identity); routeErr == nil {
				infoPath, pathErr := discovered.Path(opencodeapi.Info, "")
				if pathErr != nil {
					return pathErr
				}
				if info, code, err := api(opencodeapi.Info.Method(), infoPath, nil); err == nil && code == http.StatusOK {
					routes = discovered
					if v := parseOpenCodeInfoVersion(info); v != "" && v != version {
						if updated, uerr := d.discoverOpenCodeRoutes(ctx, base, password, v, identity); uerr == nil {
							routes = updated
						}
					}
					break
				}
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
			}
		}
		deletePath, err := routes.Path(opencodeapi.DeleteSession, r.NativeID)
		if err != nil {
			return err
		}
		_, code, err := api(opencodeapi.DeleteSession.Method(), deletePath, nil)
		if err != nil {
			return err
		}
		if code != http.StatusOK && code != http.StatusNoContent && code != http.StatusNotFound {
			return fmt.Errorf("opencode delete HTTP %d", code)
		}
	}
	return nil
}

// removeWorkerFolder removes one worker's private folder, or any folder that
// the daemon made for a worker.
func removeWorkerFolder(dir string) error {
	makeWritable(dir)
	// The removal reports the real reason, including a folder that could not
	// be made writable.
	return os.RemoveAll(dir)
}

// makeWritable gives the owner full access to every directory under dir. Go
// writes its module cache read-only, and a tool can leave a directory such as
// caddy's data folder with no read bit. A file can only be unlinked with write
// permission on the folder that holds it, and a folder can only be listed with
// read permission, so one such directory makes every later removal fail for
// ever. A walk does not follow symlinks, so nothing outside dir is changed.
func makeWritable(dir string) {
	_ = filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil || !e.IsDir() {
			return nil
		}
		info, err := e.Info()
		if err != nil || info.Mode().Perm()&0o700 == 0o700 {
			return nil
		}
		_ = os.Chmod(path, info.Mode().Perm()|0o700)
		return nil
	})
}

// folderBytes counts the regular files under dir. Shared harness database free
// pages cannot be reported as reclaimed filesystem space.
func folderBytes(dir string) int64 {
	var size int64
	_ = filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			if info, err := e.Info(); err == nil {
				size += info.Size()
			}
		}
		return nil
	})
	return size
}

// Count matching rollout files only; shared database pages may remain allocated.
func codexWorkerBytes(home, id string) int64 {
	var size int64
	for _, sub := range []string{"sessions", "archived_sessions"} {
		_ = filepath.WalkDir(filepath.Join(home, sub), func(path string, e fs.DirEntry, err error) error {
			if err == nil && e.Type().IsRegular() && strings.HasSuffix(e.Name(), "-"+id+".jsonl") {
				if info, err := e.Info(); err == nil {
					size += info.Size()
				}
			}
			return nil
		})
	}
	return size
}

// Do not expose harness stderr, which may contain paths or credentials, in logs.
// Keep the classification separate from safety errors such as a live worker.
type codexWorkerDeleteError struct {
	cause error
}

func (e *codexWorkerDeleteError) Error() string { return fmt.Sprintf("codex delete: %v", e.cause) }
func (e *codexWorkerDeleteError) Unwrap() error { return e.cause }

func codexWorkerThreadNotFound(text, id string) bool {
	for _, subject := range []string{"thread", "session"} {
		if strings.Contains(text, subject+" not found") || strings.Contains(text, subject+" "+id+" not found") || strings.Contains(text, "no "+subject+" found") {
			return true
		}
	}
	return false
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
	if r.Harness == "codex" && r.NativeID != "" {
		if _, err := uuid.Parse(r.NativeID); err != nil {
			return workerSessionSafetyError("invalid worker thread ID: " + err.Error())
		}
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

// workerSessionCleanupBudget bounds how many rows one cleanup pass attempts.
// At the default 10-minute interval, 100 rows drains a 1200-row backlog in
// about 2 hours while each pass stays bounded by its 2-minute timeout.
var workerSessionCleanupBudget = 100

// A bounded pass, also guarded against overlap. Move past the last attempted
// row so a backlog of failed deletions cannot starve later workers.
func (d *Daemon) cleanupWorkerSessions(ctx context.Context) {
	if !d.workerSessionCleanupRunning.CompareAndSwap(false, true) {
		return
	}
	defer d.workerSessionCleanupRunning.Store(false)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	keep, keepLimited := d.workerKeepDuration()
	if !keepLimited {
		return
	}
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
	now := d.cleanupNow()
	// Check branch retention only for non-resumable rows that are past MaxAge
	// but not yet past workers.keep_days, using at most one git call per project.
	var checkRetained []workerRow
	for _, r := range rows {
		if r.EndedReason == "" || !r.Reported || r.StartedAt.Add(set.MaxAge).After(now) || d.workerFolderIsStuck(r.ID) {
			continue
		}
		if !r.Resumable && workerEndTime(r).Add(keep).After(now) {
			checkRetained = append(checkRetained, r)
		}
	}
	var retained map[string]bool
	if len(checkRetained) > 0 {
		retained = d.workerRetainedMap(ctx, checkRetained)
	}
	attempted := 0
	for i := 0; i < len(rows) && attempted < workerSessionCleanupBudget && ctx.Err() == nil; i++ {
		r := rows[(start+i)%len(rows)]
		// A folder given up by dropWorkerRow stays skipped until a restart.
		if r.EndedReason == "" || !r.Reported || r.StartedAt.Add(set.MaxAge).After(now) || d.workerFolderIsStuck(r.ID) {
			continue
		}
		keepByRetention := (r.Resumable || retained[r.ID]) && workerEndTime(r).Add(keep).After(now)
		if keepByRetention {
			continue
		}
		attempted++
		d.workerSessionCleanupCursor = r.ID
		if d.cleanupWorkerSessionRow(ctx, r) && r.Resumable {
			d.Logf("worker.cleaned worker=%s session=%s (ended more than %s ago)", r.ID, r.SessionID, keep)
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

// workerFolderStuck says whether a failed removal can never succeed for the
// daemon's user: a permission error while another user owns a path in the
// folder, which only that user can change. Any other error may pass on a retry.
func workerFolderStuck(err error, blocked bool) bool {
	return blocked && errors.Is(err, fs.ErrPermission)
}

// folderUsage counts the regular files under dir, as folderBytes does, and in
// the same walk finds the first path under dir that another user owns. It runs
// before the removal: a path another user owns, and the folders above it, can
// survive a failed removal, but the removal may also delete entries that the
// daemon's user can reach, so the owner must be read first.
func (d *Daemon) folderUsage(dir string) (size int64, foreign string, owner int, found bool) {
	me := os.Getuid()
	_ = filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if e == nil {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return nil
		}
		if e.Type().IsRegular() {
			size += info.Size()
		}
		if !found {
			if uid, ok := d.pathOwner(p, info); ok && uid != me {
				foreign, owner, found = p, uid, true
			}
		}
		return nil
	})
	return size, foreign, owner, found
}

// pathOwner is the uid that owns a path. The info is read without following a
// link, so a link does not name its target's owner.
func (d *Daemon) pathOwner(path string, info fs.FileInfo) (int, bool) {
	if d.cfg.testPathOwner != nil {
		return d.cfg.testPathOwner(path)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(st.Uid), true
}

// ownerName names a uid for a log line, and falls back to the number.
func ownerName(uid int) string {
	if u, err := user.LookupId(strconv.Itoa(uid)); err == nil {
		return u.Username
	}
	return "uid " + strconv.Itoa(uid)
}

// markWorkerFolderStuck records a worker folder that the daemon's user cannot
// remove, so the record pass and the folder sweep stop retrying it. The record
// is kept in memory: after a restart the folder is tried once more.
func (d *Daemon) markWorkerFolderStuck(id string) {
	d.workerFoldersStuckMu.Lock()
	defer d.workerFoldersStuckMu.Unlock()
	if d.workerFoldersStuck == nil {
		d.workerFoldersStuck = map[string]bool{}
	}
	d.workerFoldersStuck[id] = true
}

func (d *Daemon) workerFolderIsStuck(id string) bool {
	d.workerFoldersStuckMu.Lock()
	defer d.workerFoldersStuckMu.Unlock()
	return d.workerFoldersStuck[id]
}
