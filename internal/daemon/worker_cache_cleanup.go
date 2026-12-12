package daemon

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

var (
	workerCacheCleanFirstDelay = time.Minute
	workerCacheCleanEvery      = time.Hour
)

// sameDir tells whether two paths name the same folder, following symlinks.
func sameDir(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	cleanA, cleanB := filepath.Clean(a), filepath.Clean(b)
	if cleanA == cleanB {
		return true
	}
	realA, err1 := filepath.EvalSymlinks(cleanA)
	realB, err2 := filepath.EvalSymlinks(cleanB)
	return err1 == nil && err2 == nil && realA == realB
}

func sizeText(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d bytes", n)
}

// cacheInUseFor is how long after its last write a cache folder is left alone:
// a build that runs now may be reading it.
const cacheInUseFor = 70 * time.Minute

// cacheFolder is one entry of the cache home, which a tool made for itself.
type cacheFolder struct {
	path    string
	size    int64
	written time.Time // the newest write in it
}

// readCacheFolder sizes one entry and finds its newest write. Folder times
// count: files unpacked from a package keep the package's old dates.
func readCacheFolder(path string) cacheFolder {
	f := cacheFolder{path: path}
	_ = filepath.WalkDir(path, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		if info.Mode().IsRegular() {
			f.size += info.Size()
		}
		if info.ModTime().After(f.written) {
			f.written = info.ModTime()
		}
		return nil
	})
	return f
}

// cacheFolders lists the entries of dir.
func cacheFolders(dir string) []cacheFolder {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []cacheFolder
	for _, entry := range entries {
		out = append(out, readCacheFolder(filepath.Join(dir, entry.Name())))
	}
	return out
}

// trimCache removes the folders of the workers' cache home that were not
// written for maxAge (when it is above zero). While the rest is over maxBytes
// it removes the folder written longest ago, until lowBytes. A folder goes as a
// whole: what is in it is its tool's business, and a cache with holes can break
// a build. A folder written within cacheInUseFor stays, so the cache can stay
// above the cap while builds run, and the log line says so.
func (d *Daemon) trimCache(maxAge time.Duration, maxBytes, lowBytes int64) uint64 {
	if maxAge <= 0 && maxBytes <= 0 {
		return 0
	}
	if maxBytes > 0 && (lowBytes <= 0 || lowBytes >= maxBytes) {
		lowBytes = maxBytes * 2 / 3
	}
	folders := cacheFolders(d.workerCacheHome())
	slices.SortFunc(folders, func(a, b cacheFolder) int { return a.written.Compare(b.written) })
	var total int64
	for _, f := range folders {
		total += f.size
	}
	if total == 0 {
		return 0
	}
	now := time.Now()
	overCap := maxBytes > 0 && total > maxBytes
	var freed uint64
	for _, f := range folders {
		idle := now.Sub(f.written)
		old := maxAge > 0 && idle > maxAge
		big := overCap && total > lowBytes
		if idle < cacheInUseFor || !old && !big {
			continue
		}
		if err := removeWorkerFolder(f.path); err != nil {
			continue
		}
		total -= f.size
		freed += uint64(f.size)
	}
	if d.log != nil {
		line := fmt.Sprintf("cache trim: %d bytes freed (%d bytes left, cap %d, low %d)", freed, total, maxBytes, lowBytes)
		if overCap && total > lowBytes {
			line += "; stopped: what is left was written in the last 70m"
		}
		d.Logf("%s", line)
	}
	return freed
}

// orphanAgentNetTmpAge is how long an agent-net-* temp folder next to the
// workers' temp folder must be idle before the sweep removes it. Sandboxes and test
// scripts make these folders; a sandbox can leave them read-only.
const orphanAgentNetTmpAge = 6 * time.Hour

// workerTrimRoot is the folder whose agent-net-* entries the sweep removes:
// /tmp, or the parent of a temp folder the owner named.
func (d *Daemon) workerTrimRoot() string {
	if d.cfg.testTrimRoot != "" {
		return d.cfg.testTrimRoot
	}
	if dir := d.namedWorkerTmp(); dir != "" {
		return filepath.Dir(dir)
	}
	return filepath.Dir(workerTmpDiskDir)
}

// cleanWorkerTmp removes what is in the workers' temp folders and was not
// written for maxAge, and every other agent-net-* temp folder idle for six
// hours. Checking open file handles across builds is not checkable portably, so
// age limits and file mtimes inside each entry guard active builds.
func (d *Daemon) cleanWorkerTmp(now time.Time, maxAge time.Duration) uint64 {
	var freed uint64
	if maxAge > 0 {
		// Both folders can hold worker runs: the RAM one for workers without a
		// sandbox of their own and the disk one for the others.
		dirs := []string{workerTmpDiskDir, workerTmpShmDir}
		if named := d.namedWorkerTmp(); named != "" {
			dirs = []string{named}
		}
		for _, dir := range dirs {
			freed += cleanTmpFolder(dir, now, maxAge)
		}
	}
	freed += d.cleanOrphanAgentNetTmp(now)
	if freed > 0 && d.log != nil {
		d.Logf("worker tmp cleanup: %d bytes freed", freed)
	}
	return freed
}

// cleanOrphanAgentNetTmp removes the agent-net-* folders under the trim root
// that no file was written in for six hours. It keeps the cache and the temp
// folders themselves by name, which can look idle too.
func (d *Daemon) cleanOrphanAgentNetTmp(now time.Time) uint64 {
	entries, err := os.ReadDir(d.workerTrimRoot())
	if err != nil {
		return 0
	}
	keep := []string{d.workerCacheHome(), d.namedWorkerTmp(), workerTmpDiskDir, workerTmpShmDir}
	var freed uint64
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "agent-net-") {
			continue
		}
		dir := filepath.Join(d.workerTrimRoot(), entry.Name())
		taken := false
		for _, k := range keep {
			if k != "" && sameDir(dir, k) {
				taken = true
				break
			}
		}
		if taken || folderWrittenSince(dir, now.Add(-orphanAgentNetTmpAge)) {
			continue
		}
		size := uint64(folderBytes(dir))
		if err := removeWorkerFolder(dir); err == nil {
			freed += size
		}
	}
	return freed
}

// folderWrittenSince reports whether a file or folder under dir was written
// after since.
func folderWrittenSince(dir string, since time.Time) bool {
	found := false
	_ = filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		if info.ModTime().After(since) {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// cleanTmpFolder removes the old entries of one temp folder (see
// cleanWorkerTmp).
func cleanTmpFolder(dir string, now time.Time, maxAge time.Duration) uint64 {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	var freed uint64
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if info, err := entry.Info(); err != nil || now.Sub(info.ModTime()) < maxAge || folderWrittenSince(path, now.Add(-maxAge)) {
			continue
		}
		size := uint64(folderBytes(path))
		if err := removeWorkerFolder(path); err == nil {
			freed += size
		}
	}
	return freed
}

func (d *Daemon) diskMaxUsagePct() (float64, bool) {
	if d.cfg.testDiskPercent != nil {
		return d.cfg.testDiskPercent("")
	}
	var maxPct float64
	var found bool
	for _, path := range []string{d.cfg.StateDir, d.workerCacheHome()} {
		if path == "" {
			continue
		}
		probe := path
		for probe != "" && probe != "." && probe != "/" {
			if _, err := os.Stat(probe); err == nil {
				break
			}
			probe = filepath.Dir(probe)
		}
		if pct, ok := diskPercentUsed(probe); ok {
			if !found || pct > maxPct {
				maxPct = pct
			}
			found = true
		}
	}
	return maxPct, found
}

// diskIntakeSubject is the disk warning's intake subject. With the machine the
// gateway adds, it deduplicates one entry per machine.
const diskIntakeSubject = "disk"

func (d *Daemon) checkDiskWarning(ctx context.Context, now time.Time) error {
	pct, ok := d.diskMaxUsagePct()
	if !ok {
		return nil
	}
	d.diskWarnMu.Lock()
	if d.diskWarningUpdating {
		d.diskWarnMu.Unlock()
		return nil
	}
	// Reserve the transition so concurrent checks cannot report twice.
	d.diskWarningUpdating = true
	active, cleared := d.diskWarningActive, d.diskWarningCleared
	d.diskWarnMu.Unlock()
	defer func() {
		d.diskWarnMu.Lock()
		d.diskWarningActive, d.diskWarningCleared = active, cleared
		d.diskWarningUpdating = false
		d.diskWarnMu.Unlock()
	}()

	const (
		warnThreshold  = 85.0
		clearThreshold = 80.0
	)

	if pct >= warnThreshold {
		// Free space at once, not only at the next hourly cleanup.
		settings := d.workerSettings("")
		d.trimCache(settings.CacheMaxAge, settings.CacheMaxBytes, settings.CacheLowBytes)
		wasActive := active
		text := fmt.Sprintf("Disk space low on %s: %.0f%% used (worker cache %s of %s cap)",
			d.hostName(), pct, sizeText(folderBytes(d.workerCacheHome())), sizeText(settings.CacheMaxBytes))
		active, cleared = true, false
		if !wasActive && d.log != nil {
			d.Logf("disk.warning raised: %s", text)
		}
		return nil
	}

	if pct < clearThreshold && (active || !cleared) {
		if active && d.log != nil {
			d.Logf("disk.warning cleared: %.1f%% used", pct)
		}
		active, cleared = false, true
	}

	return nil
}

func (d *Daemon) cleanWorkerCachesAndDisk(ctx context.Context, now time.Time) uint64 {
	snap := d.SettingsSnapshot()
	settings := d.workerSettingsWith(snap, "")
	cacheFreed := d.trimCache(settings.CacheMaxAge, settings.CacheMaxBytes, settings.CacheLowBytes)
	tmpFreed := d.cleanWorkerTmp(now, settings.TmpMaxAge)
	stateFreed := d.cleanEndedWorkerState(now)
	totalFreed := cacheFreed + tmpFreed + stateFreed
	if d.log != nil {
		d.Logf("cache cleanup: cache %d bytes freed, tmp %d bytes freed, state %d bytes freed, total %d bytes freed",
			cacheFreed, tmpFreed, stateFreed, totalFreed)
	}
	_ = d.checkDiskWarning(ctx, now)
	return totalFreed
}

func (d *Daemon) workerCacheCleanupLoop(ctx context.Context) {
	first := workerCacheCleanFirstDelay
	if d.cfg.testWorkerCacheCleanFirst != 0 {
		first = d.cfg.testWorkerCacheCleanFirst
	}
	every := workerCacheCleanEvery
	if d.cfg.testWorkerCacheCleanEvery != 0 {
		every = d.cfg.testWorkerCacheCleanEvery
	}
	runEvery(ctx, first, every, func() {
		d.cleanWorkerCachesAndDisk(ctx, time.Now())
	})
}
