package daemon

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeCacheEntry creates one file of size bytes with an mtime.
func writeCacheEntry(t *testing.T, dir, name string, size int, mtime time.Time) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), size), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	return path
}

// cacheFolderAt makes a tool's folder in the cache home, holding size bytes and
// last written at written. It returns the folder.
func cacheFolderAt(t *testing.T, home, tool string, size int, written time.Time) string {
	t.Helper()
	dir := filepath.Join(home, tool)
	file := writeCacheEntry(t, dir, filepath.Join("sub", "entry"), size, written)
	for _, p := range []string{filepath.Dir(file), dir} {
		if err := os.Chtimes(p, written, written); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// wantKept checks which paths are still there.
func wantKept(t *testing.T, kept, gone []string) {
	t.Helper()
	for _, p := range kept {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s should be kept: %v", p, err)
		}
	}
	for _, p := range gone {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s should be removed, stat error: %v", p, err)
		}
	}
}

func TestCacheSizeCapDefaults(t *testing.T) {
	s := WorkerSettings{}.filled()
	if s.CacheMaxBytes != 15<<30 {
		t.Errorf("cache_max_bytes default = %d, want %d", s.CacheMaxBytes, int64(15)<<30)
	}
	if s.CacheLowBytes != 10<<30 {
		t.Errorf("cache_low_bytes default = %d, want %d", s.CacheLowBytes, int64(10)<<30)
	}
}

// A cache folder goes whole, and only when nothing was written in it for the
// whole age: files unpacked from a package keep the package's old dates.
func TestCacheTrimRemovesIdleFoldersWhole(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	idle := cacheFolderAt(t, home, "idle", 100, now.Add(-30*time.Hour))
	used := cacheFolderAt(t, home, "used", 100, now.Add(-2*time.Hour))
	oldDated := writeCacheEntry(t, used, filepath.Join("sub", "unpacked"), 100, now.Add(-1000*time.Hour))
	// Some tools write their downloads read-only.
	if err := os.Chmod(filepath.Join(idle, "sub"), 0o500); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{cfg: Config{WorkerCache: home}}
	if freed := d.trimCache(24*time.Hour, 0, 0); freed != 100 {
		t.Errorf("freed = %d, want 100", freed)
	}
	wantKept(t, []string{oldDated}, []string{idle})
}

func TestCacheSizeCapRemovesTheFoldersWrittenLongestAgo(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	oldest := cacheFolderAt(t, home, "c-oldest", 1024, now.Add(-20*time.Hour))
	middle := cacheFolderAt(t, home, "a-middle", 1024, now.Add(-10*time.Hour))
	newest := cacheFolderAt(t, home, "b-newest", 1024, now.Add(-2*time.Hour))
	var logs bytes.Buffer
	d := &Daemon{cfg: Config{WorkerCache: home}, log: log.New(&logs, "", 0)}
	if freed := d.trimCache(0, 4096, 2048); freed != 0 {
		t.Fatalf("trimmed under the cap: %d", freed)
	}
	if freed := d.trimCache(0, 2500, 2048); freed != 1024 {
		t.Fatalf("freed = %d, want 1024", freed)
	}
	wantKept(t, []string{middle, newest}, []string{oldest})
	if !strings.Contains(logs.String(), "cache trim: 1024 bytes freed (2048 bytes left") {
		t.Errorf("log %q does not say what was freed", logs.String())
	}
}

// A folder written a short while ago may be read by a build that runs now.
func TestCacheTrimKeepsFoldersWrittenInTheLast70Minutes(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	busy := cacheFolderAt(t, home, "busy", 1024, now.Add(-65*time.Minute))
	quiet := cacheFolderAt(t, home, "quiet", 1024, now.Add(-90*time.Minute))
	var logs bytes.Buffer
	d := &Daemon{cfg: Config{WorkerCache: home}, log: log.New(&logs, "", 0)}
	d.trimCache(time.Minute, 512, 256)
	wantKept(t, []string{busy}, []string{quiet})
	if !strings.Contains(logs.String(), "stopped: what is left was written in the last 70m") {
		t.Errorf("log %q does not say why the trim stopped", logs.String())
	}
}

func TestDiskWarningTrimsTheCacheAndNamesItsSize(t *testing.T) {
	isolateDaemonCaches(t)
	now := time.Now()
	home := t.TempDir()
	oldest := cacheFolderAt(t, home, "old", 2048, now.Add(-10*time.Hour))
	cacheFolderAt(t, home, "new", 1024, now.Add(-time.Hour))

	var buf bytes.Buffer
	d := &Daemon{
		log: log.New(&buf, "", 0),
		cfg: Config{
			NodeID:          "n_test",
			Hostname:        "test-node",
			WorkerCache:     home,
			Workers:         WorkerSettings{CacheMaxBytes: 2048, CacheLowBytes: 1024},
			testDiskPercent: func(string) (float64, bool) { return 90, true },
		},
	}
	if err := d.checkDiskWarning(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"disk.warning raised:", "worker cache 1.0 KB of 2.0 KB cap"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("log %q does not contain %q", buf.String(), want)
		}
	}
	wantKept(t, nil, []string{oldest})
}

// The hourly cleanup leaves the caches in the owner's home folder alone, and a
// zero age turns each trim off.
func TestWorkerCacheCleanupLeavesTheRest(t *testing.T) {
	isolateDaemonCaches(t)
	now := time.Now()
	old := now.Add(-100 * time.Hour)
	homeDir, cache, tmp := t.TempDir(), t.TempDir(), t.TempDir()
	owners := []string{
		cacheFolderAt(t, filepath.Join(homeDir, ".cache"), "tool", 100, old),
		cacheFolderAt(t, filepath.Join(homeDir, "Library", "Caches"), "tool", 100, old),
	}
	idle := cacheFolderAt(t, cache, "tool", 100, old)
	leftover := writeCacheEntry(t, tmp, "leftover", 100, old)
	t.Setenv("HOME", homeDir)

	d := &Daemon{cfg: Config{HomeDir: homeDir, WorkerCache: cache, WorkerTmp: tmp, testTrimRoot: t.TempDir(),
		Workers: WorkerSettings{CacheMaxAge: -1, TmpMaxAge: -1}}}
	if freed := d.cleanWorkerCachesAndDisk(context.Background(), now); freed != 0 {
		t.Fatalf("freed %d with the trims off", freed)
	}
	wantKept(t, append(owners, idle, leftover), nil)

	d.cfg.Workers = WorkerSettings{}
	d.cleanWorkerCachesAndDisk(context.Background(), now)
	wantKept(t, owners, []string{idle})
}

// Use a real link: testGatewayCall bypasses the mutex acquisition in call.
func TestDiskWarningGatewayNoDeadlock(t *testing.T) {
	for _, clear := range []bool{false, true} {
		name := "Raise"
		if clear {
			name = "Clear"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := startGateway(t, t.TempDir(), "")
			n := startNodeCfg(t, g, nodeOpts{}, func(cfg *Config) {
				cfg.testDiskPercent = func(string) (float64, bool) {
					if clear {
						return 70, true
					}
					return 90, true
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if clear {
				n.d.diskWarningActive = true
			}
			done := make(chan error, 1)
			go func() { done <- n.d.checkDiskWarning(ctx, time.Now()) }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("checkDiskWarning did not return within 2 seconds")
			}
			if n.d.diskWarningActive != !clear {
				t.Fatalf("diskWarningActive = %v, want %v", n.d.diskWarningActive, !clear)
			}
		})
	}
}

func TestDiskWarningHysteresis(t *testing.T) {
	isolateDaemonCaches(t)
	var simPct float64

	d := &Daemon{
		cfg: Config{
			NodeID:          "n_test",
			Hostname:        "test-node",
			StateDir:        t.TempDir(),
			testDiskPercent: func(path string) (float64, bool) { return simPct, true },
		},
	}
	now := time.Now()
	check := func(pct float64) {
		t.Helper()
		simPct = pct
		if err := d.checkDiskWarning(context.Background(), now); err != nil {
			t.Fatal(err)
		}
	}

	check(86)
	if !d.diskWarningActive {
		t.Fatalf("at 86%%: active=%v", d.diskWarningActive)
	}
	check(82)
	if !d.diskWarningActive {
		t.Fatalf("at 82%%: active=%v", d.diskWarningActive)
	}
	check(79)
	if d.diskWarningActive || !d.diskWarningCleared {
		t.Fatalf("at 79%%: active=%v cleared=%v", d.diskWarningActive, d.diskWarningCleared)
	}
	check(86)
	if !d.diskWarningActive || d.diskWarningCleared {
		t.Fatalf("after re-crossing 85%%: active=%v cleared=%v", d.diskWarningActive, d.diskWarningCleared)
	}
}

func TestDiskWarningRestartKeepsOpenEntryBetweenMarks(t *testing.T) {
	isolateDaemonCaches(t)
	var simPct float64
	d := &Daemon{
		cfg: Config{
			NodeID:          "n_test",
			Hostname:        "test-node",
			StateDir:        t.TempDir(),
			testDiskPercent: func(string) (float64, bool) { return simPct, true },
		},
	}
	check := func(pct float64) {
		t.Helper()
		simPct = pct
		if err := d.checkDiskWarning(context.Background(), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	check(84)
	if d.diskWarningActive || d.diskWarningCleared {
		t.Fatalf("at 84%%: active=%v cleared=%v", d.diskWarningActive, d.diskWarningCleared)
	}
	check(79)
	if d.diskWarningActive || !d.diskWarningCleared {
		t.Fatalf("at 79%%: active=%v cleared=%v", d.diskWarningActive, d.diskWarningCleared)
	}
}

// An agent-net-* temp folder the test scripts or a sandbox left behind is
// removed after six idle hours, while the cache, the temp folder and a
// recent folder stay.
func TestWorkerCacheCleanupSweepsOrphanAgentNetTmp(t *testing.T) {
	isolateDaemonCaches(t)
	now := time.Now()
	root := t.TempDir()
	tmpDir := filepath.Join(root, "agent-net-tmp")
	cacheDir := filepath.Join(root, "agent-net-cache")
	orphanRoot := filepath.Join(root, "agent-net-orphan")
	orphan := filepath.Join(orphanRoot, "private")
	recent := filepath.Join(root, "agent-net-recent")
	other := filepath.Join(root, "other-folder")
	for _, dir := range []string{tmpDir, cacheDir, orphan, recent, other} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{tmpDir, cacheDir, orphan, recent, other} {
		if err := os.WriteFile(filepath.Join(dir, "file"), []byte("data"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	old := now.Add(-7 * time.Hour)
	for _, dir := range []string{tmpDir, cacheDir, orphan, other} {
		if err := os.Chtimes(filepath.Join(dir, "file"), old, old); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(orphanRoot, old, old); err != nil {
		t.Fatal(err)
	}

	d := &Daemon{
		cfg: Config{WorkerCache: cacheDir, WorkerTmp: tmpDir, testTrimRoot: root},
	}
	freed := d.cleanWorkerTmp(now, 0)
	if freed == 0 {
		t.Fatal("the orphan sweep freed nothing")
	}
	if _, err := os.Stat(filepath.Join(root, "agent-net-orphan")); !os.IsNotExist(err) {
		t.Errorf("orphan folder idle for seven hours was kept: %v", err)
	}
	for _, kept := range []string{tmpDir, cacheDir, recent, other} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("%s should be kept: %v", kept, err)
		}
	}
}

// A test daemon, also a bare one, never uses the real cache or temp folder.
func TestWorkerCacheTestDaemonIsolation(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	bare, err := New(Config{StateDir: t.TempDir(), SocketPath: filepath.Join(shortDir(t), "d.sock")})
	if err != nil {
		t.Fatal(err)
	}
	for name, d := range map[string]*Daemon{"node": startNode(t, g, nodeOpts{}).d, "worker node": startWorkerNode(t, g, shortSet, nil).d, "bare": bare} {
		for _, dir := range []string{d.workerCacheHome(), d.namedWorkerTmp()} {
			if !testTempFolder(dir) {
				t.Errorf("%s daemon: %q is not inside a test temp folder", name, dir)
			}
		}
	}
}
