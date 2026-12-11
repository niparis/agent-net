package daemon

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// mergerSettingsEnv is the env block of the Claude settings a merger starts
// with, for the merger folder of one project.
func mergerSettingsEnv(t *testing.T, d *Daemon, folder string) map[string]string {
	t.Helper()
	var settings struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal([]byte(d.mergerClaudeSettings(folder)), &settings); err != nil {
		t.Fatal(err)
	}
	return settings.Env
}

// A merger keeps one Rust target folder per project. It sits in the daemon's
// state folder, not in the merger's worktree, so a merger that starts again in
// a new worktree still builds into the warm folder.
func TestMergerSettingsGiveEachProjectItsRustTarget(t *testing.T) {
	root := t.TempDir()
	d := &Daemon{cfg: Config{StateDir: root, WorkerGoCache: filepath.Join(root, "gocache")}}
	garden := filepath.Join(root, "mergers", "garden")
	first := mergerSettingsEnv(t, d, garden)
	second := mergerSettingsEnv(t, d, garden)

	target := first["CARGO_TARGET_DIR"]
	if target == "" {
		t.Fatalf("merger env %v has no CARGO_TARGET_DIR", first)
	}
	if second["CARGO_TARGET_DIR"] != target {
		t.Fatalf("second merger start gets %q, the first got %q", second["CARGO_TARGET_DIR"], target)
	}
	if !pathWithin(filepath.Join(root, "merger-targets"), target) {
		t.Fatalf("target %s is not under the merger target folder of the state folder", target)
	}
	if pathWithin(filepath.Join(root, "mergers"), target) {
		t.Fatalf("target %s is inside a merger worktree, which a new start replaces", target)
	}
	if other := mergerSettingsEnv(t, d, filepath.Join(root, "mergers", "tenebrae"))["CARGO_TARGET_DIR"]; other == "" || other == target {
		t.Fatalf("another project shares the target %q", other)
	}
	if first["GOCACHE"] != d.workerGoCacheDir() {
		t.Fatalf("merger GOCACHE = %q, want the shared worker cache %q", first["GOCACHE"], d.workerGoCacheDir())
	}
}

// A merger resumed by the daemon, for example after a restart, gets the same
// Rust target as its start.
func TestMergerResumeKeepsItsRustTarget(t *testing.T) {
	d := &Daemon{log: log.New(io.Discard, "", 0)}
	d.cfg.StateDir = t.TempDir()
	d.cfg.testGatewayCall = func(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
		return nil, true, errNotConnected
	}
	folder := filepath.Join(d.cfg.StateDir, "mergers", "garden")
	spec, _ := d.claudeResumeSpec(protocol.AgentView{SessionID: "s-merger", Type: "merger", NativeID: "n1", Cwd: folder})
	var settings struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal([]byte(spec.Settings), &settings); err != nil {
		t.Fatal(err)
	}
	if got, want := settings.Env["CARGO_TARGET_DIR"], d.mergerTargetDir(folder); got == "" || got != want {
		t.Fatalf("resumed merger CARGO_TARGET_DIR = %q, want %q", got, want)
	}
}

// writeTargetFolder makes a merger target folder with one file of size bytes
// and sets every entry's mtime, so the trim sees how long the folder was idle.
func writeTargetFolder(t *testing.T, root, project string, size int, mtime time.Time) string {
	t.Helper()
	dir := filepath.Join(root, project)
	writeCacheEntry(t, dir, filepath.Join("debug", "libdep.rlib"), size, mtime)
	for _, p := range []string{dir, filepath.Join(dir, "debug")} {
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func targetTrimDaemon(t *testing.T) (*Daemon, string) {
	t.Helper()
	root := t.TempDir()
	return &Daemon{cfg: Config{StateDir: root}, log: log.New(io.Discard, "", 0)}, filepath.Join(root, "merger-targets")
}

// Over the cap, the trim removes the idle folders oldest first until the total
// is at or below the low mark.
func TestMergerTargetTrimRemovesOldestFirstOverCap(t *testing.T) {
	d, root := targetTrimDaemon(t)
	now := time.Now()
	oldest := writeTargetFolder(t, root, "garden", 1024, now.Add(-10*time.Hour))
	middle := writeTargetFolder(t, root, "tenebrae", 1024, now.Add(-5*time.Hour))
	newest := writeTargetFolder(t, root, "ingest", 1024, now.Add(-1*time.Hour))

	// 3 KiB total, cap 2 KiB, low mark 1.5 KiB: the oldest goes, which leaves
	// 2 KiB, still over the low mark, so the middle one goes too.
	freed := d.trimMergerTargets(2*1024, 1536)
	if freed != 2048 {
		t.Fatalf("freed %d bytes, want 2048", freed)
	}
	for _, gone := range []string{oldest, middle} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("%s should be removed, stat error: %v", gone, err)
		}
	}
	if _, err := os.Stat(newest); err != nil {
		t.Errorf("%s should be kept: %v", newest, err)
	}
}

// A folder written in the last 70 minutes may belong to a build that is running
// now, so the trim stops at it instead of removing it.
func TestMergerTargetTrimKeepsFoldersWrittenRecently(t *testing.T) {
	d, root := targetTrimDaemon(t)
	now := time.Now()
	old := writeTargetFolder(t, root, "garden", 1024, now.Add(-3*time.Hour))
	recent := writeTargetFolder(t, root, "tenebrae", 1024, now.Add(-10*time.Minute))
	newest := writeTargetFolder(t, root, "ingest", 1024, now.Add(-5*time.Minute))

	// The old folder goes. The recent one is over the low mark but too young,
	// so the trim stops there and the newest folder stays too.
	freed := d.trimMergerTargets(2*1024, 1024)
	if freed != 1024 {
		t.Fatalf("freed %d bytes, want 1024", freed)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("%s should be removed, stat error: %v", old, err)
	}
	for _, kept := range []string{recent, newest} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("%s should be kept: %v", kept, err)
		}
	}
}

// The newest folder is the warm one of the latest merge. It stays even when it
// alone is over the cap, so a big project never goes cold between two merges.
func TestMergerTargetTrimKeepsTheNewestFolder(t *testing.T) {
	d, root := targetTrimDaemon(t)
	only := writeTargetFolder(t, root, "garden", 4096, time.Now().Add(-3*time.Hour))

	if freed := d.trimMergerTargets(1024, 512); freed != 0 {
		t.Fatalf("freed %d bytes from the only folder, want 0", freed)
	}
	if _, err := os.Stat(only); err != nil {
		t.Fatalf("the newest folder should be kept: %v", err)
	}
}

// The owner's own target folders are not merger folders, so no trim touches
// them, however old and large they are.
func TestMergerTargetTrimLeavesOwnerTargetsAlone(t *testing.T) {
	d, root := targetTrimDaemon(t)
	owner := filepath.Join(t.TempDir(), "uadd3", "target")
	writeCacheEntry(t, owner, filepath.Join("debug", "big.rlib"), 8192, time.Now().Add(-30*time.Hour))
	writeTargetFolder(t, root, "garden", 1024, time.Now().Add(-4*time.Hour))
	writeTargetFolder(t, root, "tenebrae", 1024, time.Now().Add(-3*time.Hour))

	d.trimMergerTargets(1024, 512)
	if _, err := os.Stat(filepath.Join(owner, "debug", "big.rlib")); err != nil {
		t.Fatalf("the owner's target folder was touched: %v", err)
	}
}

// The hourly cleanup applies the worker cache cap to the merger target folders
// too, so the disk cannot fill with them.
func TestHourlyCleanupTrimsMergerTargets(t *testing.T) {
	isolateDaemonCaches(t)
	now := time.Now()
	d := &Daemon{
		cfg: Config{
			StateDir:      t.TempDir(),
			WorkerGoCache: t.TempDir(),
			HomeDir:       t.TempDir(),
			Workers:       WorkerSettings{CacheMaxBytes: 2048, CacheLowBytes: 1024},
		},
		log: log.New(io.Discard, "", 0),
	}
	root := d.mergerTargetRoot()
	oldest := writeTargetFolder(t, root, "garden", 1024, now.Add(-5*time.Hour))
	middle := writeTargetFolder(t, root, "tenebrae", 1024, now.Add(-4*time.Hour))
	newest := writeTargetFolder(t, root, "ingest", 1024, now.Add(-1*time.Hour))

	d.cleanWorkerCachesAndDisk(context.Background(), now)
	for _, gone := range []string{oldest, middle} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("%s should be removed by the hourly cleanup, stat error: %v", gone, err)
		}
	}
	if _, err := os.Stat(newest); err != nil {
		t.Errorf("%s should be kept: %v", newest, err)
	}
}
