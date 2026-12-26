package daemon

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/harnesses"
)

// roomy is a /dev/shm tmpfs with more room than the minimum.
func roomy() shmInfo { return shmInfo{tmpfs: true, free: 8 << 30} }

// useTmpFolders points the workers' temp folders at temp folders of the test,
// so no test makes a folder under the real /dev/shm or /tmp.
func useTmpFolders(t *testing.T) (shm, disk string) {
	t.Helper()
	t.Setenv("AGENT_NET_WORKER_TMPDIR", "")
	shm, disk = filepath.Join(t.TempDir(), "shm"), filepath.Join(t.TempDir(), "disk")
	prevShm, prevDisk := workerTmpShmDir, workerTmpDiskDir
	workerTmpShmDir, workerTmpDiskDir = shm, disk
	t.Cleanup(func() { workerTmpShmDir, workerTmpDiskDir = prevShm, prevDisk })
	return shm, disk
}

// tmpDaemon is a daemon with no temp folder named and /dev/shm as given.
func tmpDaemon(t *testing.T, shm shmInfo) *Daemon {
	t.Helper()
	d := commitTestDaemon(t)
	d.cfg.WorkerTmp = ""
	d.cfg.testShm = func() shmInfo { return shm }
	d.cfg.HarnessSearch = &harnesses.Options{LoginShellPATH: func(context.Context) string { return "" }}
	return d
}

// A worker gets a temp folder it can see, made before its first program runs.
// The OS wrapper and a sandbox with its own /dev cannot see the RAM folder the
// daemon makes, so those workers get the disk folder.
func TestWorkerTMPDIRPerSandbox(t *testing.T) {
	shm, disk := useTmpFolders(t)
	for _, tc := range []struct {
		name, harness, sandbox string
		shm                    shmInfo
		want                   string
	}{
		{"pi", "pi", "", roomy(), shm},
		{"opencode", "opencode", "", roomy(), shm},
		{"pi without room", "pi", "", shmInfo{tmpfs: true, free: 1 << 20}, disk},
		{"pi in the wrapper", "pi", osSandboxName, roomy(), disk},
		{"claude", "claude", "", roomy(), disk},
		{"codex", "codex", "", roomy(), disk},
		{"agy", "agy", "", roomy(), disk},
		{"cursor", "cursor", "", roomy(), disk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := tmpDaemon(t, tc.shm)
			w := envWorker(t, d)
			w.harness, w.osSandbox = tc.harness, tc.sandbox
			got := d.workerToolEnv(w)["TMPDIR"]
			if got != tc.want {
				t.Fatalf("TMPDIR = %q, want %q", got, tc.want)
			}
			if fi, err := os.Stat(got); err != nil || !fi.IsDir() {
				t.Fatalf("temp folder not made: %v", err)
			}
		})
	}
}

// Every sandbox lets a worker write the folders its environment names.
func TestWorkerMayWriteItsCacheAndTempFolders(t *testing.T) {
	useTmpFolders(t)
	d := tmpDaemon(t, roomy())
	for _, harness := range []string{"claude", "codex", "opencode", "pi", "agy", "cursor"} {
		w := envWorker(t, d)
		w.harness, w.path = harness, t.TempDir()
		env := d.workerToolEnv(w)
		fence := d.workerFence(context.Background(), w)
		want := []string{env["XDG_CACHE_HOME"], env["TMPDIR"]}
		if dir := workerUserCacheFolder(); dir != "" {
			want = append(want, dir)
		}
		for _, p := range want {
			if p == "" || !slices.Contains(fence.Write, p) || !slices.Contains(fence.Narrow, p) {
				t.Errorf("%s: %q is not writable: %+v", harness, p, fence)
			}
		}
	}
}

// Only macOS has tools that ignore XDG_CACHE_HOME, so only there does a worker
// write the user's cache folder.
func TestOnlyAMacWorkerWritesTheUserCacheFolder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	want, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if got := userCacheFolder("darwin"); got != want {
		t.Errorf("on macOS = %q, want %q", got, want)
	}
	if got := userCacheFolder("linux"); got != "" {
		t.Errorf("on Linux = %q, want none", got)
	}
}

func TestShmHasRoom(t *testing.T) {
	for _, tc := range []struct {
		name string
		shm  shmInfo
		want bool
	}{
		{"tmpfs with room", roomy(), true},
		{"tmpfs with exactly the minimum", shmInfo{tmpfs: true, free: shmMinFree}, true},
		{"tmpfs one byte short", shmInfo{tmpfs: true, free: shmMinFree - 1}, false},
		{"not a tmpfs", shmInfo{free: 8 << 30}, false},
		{"no /dev/shm to probe", shmInfo{}, false},
	} {
		if got := shmHasRoom(tc.shm); got != tc.want {
			t.Errorf("%s: shmHasRoom = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestNamedWorkerTmpWins(t *testing.T) {
	useTmpFolders(t)
	d := tmpDaemon(t, roomy())
	w := envWorker(t, d)
	named := filepath.Join(t.TempDir(), "env")
	t.Setenv("AGENT_NET_WORKER_TMPDIR", named)
	if got := d.workerToolEnv(w)["TMPDIR"]; got != named {
		t.Fatalf("AGENT_NET_WORKER_TMPDIR lost: %s", got)
	}
	d.cfg.WorkerTmp = filepath.Join(t.TempDir(), "config")
	if got := d.workerToolEnv(w)["TMPDIR"]; got != d.cfg.WorkerTmp {
		t.Fatalf("config value lost: %s", got)
	}
}

// The hourly cleanup removes old files and folders from both temp folders, but
// with a named folder it leaves them alone.
func TestWorkerTmpCleanup(t *testing.T) {
	shm, disk := useTmpFolders(t)
	now := time.Now()
	old := now.Add(-10 * time.Hour)
	makeOld := func() []string {
		var out []string
		for _, root := range []string{shm, disk} {
			sub := filepath.Join(root, "run_old")
			writeCacheEntry(t, sub, "test.bin", 4, old)
			if err := os.Chtimes(sub, old, old); err != nil {
				t.Fatal(err)
			}
			out = append(out, sub, writeCacheEntry(t, root, "go-build.tmp", 4, old))
		}
		return out
	}
	d := &Daemon{cfg: Config{StateDir: t.TempDir(), WorkerTmp: t.TempDir(), testTrimRoot: t.TempDir()}}
	paths := makeOld()
	d.cleanWorkerTmp(now, 6*time.Hour)
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s removed with a named temp folder: %v", p, err)
		}
	}
	d.cfg.WorkerTmp = ""
	d.cleanWorkerTmp(now, 6*time.Hour)
	for _, p := range paths {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("old %s kept: %v", p, err)
		}
	}
}

func TestOnlyAMacCodexWorkerKeepsTheSystemTempFolder(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	if got := codexSystemTmp("darwin"); got != os.TempDir() {
		t.Errorf("on macOS = %q, want %q", got, os.TempDir())
	}
	if got := codexSystemTmp("linux"); got != "" {
		t.Errorf("on Linux = %q, want none", got)
	}
}
