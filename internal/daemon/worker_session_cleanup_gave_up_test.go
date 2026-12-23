package daemon

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// rootOwns makes every path look owned by the daemon's user except the entries
// named name, which look owned by root. A tool that runs as root leaves such a
// folder behind on a real machine, and the test cannot create one as a user.
func rootOwns(name string) func(string) (int, bool) {
	return func(path string) (int, bool) {
		if filepath.Base(path) == name {
			return 0, true
		}
		return os.Getuid(), true
	}
}

// A worker folder that holds a folder root owns cannot be removed by the
// daemon's user, and retrying cannot change that. The pass logs the path once,
// then leaves the worker alone.
func TestWorkerCleanupGivesUpOnFolderAnotherUserOwns(t *testing.T) {
	root := t.TempDir()
	st, err := openState(filepath.Join(root, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	var logs bytes.Buffer
	d := &Daemon{st: st, log: log.New(&logs, "", 0), cfg: Config{StateDir: root, Workers: WorkerSettings{MaxAge: time.Hour}, testPathOwner: rootOwns("caddy-data")}}
	dir := filepath.Join(root, "workers", "w_stuck")
	caddy := filepath.Join(dir, "tmp", "caddy-data", "caddy")
	if err := os.MkdirAll(caddy, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := st.saveWorker(workerRow{ID: "w_stuck", Harness: "claude", EndedReason: "done", Reported: true, StartedAt: time.Now().Add(-2 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	// Without write access to workers/, the removal fails with a permission
	// error, as it does for a folder the daemon's user cannot change.
	parent := filepath.Join(root, "workers")
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })

	d.cleanupWorkerSessions(context.Background())
	if n := strings.Count(logs.String(), "worker.cleanup gave_up worker=w_stuck"); n != 1 {
		t.Fatalf("gave_up lines = %d, want 1; log: %s", n, logs.String())
	}
	if !strings.Contains(logs.String(), "caddy-data") || !strings.Contains(logs.String(), "remove it by hand") {
		t.Fatalf("gave_up line does not name the path and what to do: %s", logs.String())
	}
	if strings.Contains(logs.String(), "worker.cleanup retry") {
		t.Fatalf("gave-up folder still logged a retry: %s", logs.String())
	}

	// The removal would now succeed. Neither a later record pass nor the folder
	// sweep may try it again.
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	d.cleanupWorkerSessions(context.Background())
	d.cleanEndedWorkerState(time.Now())
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("a later pass retried the gave-up folder: %v", err)
	}
	if logs.Len() != 0 {
		t.Fatalf("a later pass logged for the gave-up folder: %s", logs.String())
	}
}

// Only a permission error that a folder owned by another user explains is
// given up. Any other error keeps retrying.
func TestWorkerFolderGivesUpOnlyOnPermissionErrorWithForeignOwner(t *testing.T) {
	permission := &fs.PathError{Op: "unlinkat", Path: "caddy", Err: syscall.EACCES}
	for _, tc := range []struct {
		name    string
		err     error
		foreign bool
		stuck   bool
	}{
		{"permission_foreign", permission, true, true},
		{"eperm_foreign", &fs.PathError{Op: "unlinkat", Path: "caddy", Err: syscall.EPERM}, true, true},
		{"permission_own", permission, false, false},
		{"io_foreign", &fs.PathError{Op: "openfdat", Path: "caddy", Err: syscall.EIO}, true, false},
		{"plain", errors.New("transient"), true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := workerFolderStuck(tc.err, tc.foreign); got != tc.stuck {
				t.Fatalf("stuck = %v, want %v", got, tc.stuck)
			}
		})
	}
}
