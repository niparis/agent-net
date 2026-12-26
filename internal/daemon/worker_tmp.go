package daemon

import (
	"os"
	"path/filepath"
	"runtime"

	"github.com/niparis/agent-net/internal/protocol"
)

// A worker writes in two folders of its own besides its worktree and the git
// folder: a cache home and a temp folder (decision 0211). Both are named to its
// tools the way the OS names them, XDG_CACHE_HOME and TMPDIR, never by a tool.
//
// Builds and test runs write many temp files that live for seconds. On a disk
// those writes wear an SSD for nothing, so on Linux a tmpfs in RAM takes them
// when it has room.
//
// The folders are variables so a test can point them at a temp folder.
var (
	// workerTmpDiskDir is the temp folder on disk: the default when no RAM folder
	// has room, on systems without /dev/shm, and for sandboxed workers.
	workerTmpDiskDir = "/tmp/agent-net-tmp"
	// workerTmpShmDir is the temp folder on /dev/shm, a tmpfs on Linux.
	workerTmpShmDir = "/dev/shm/agent-net-tmp"
)

// workerCacheName is the workers' cache home inside the state folder.
const workerCacheName = "worker-cache"

// shmMinFree is the free room /dev/shm needs before temp files go there. One
// test program is tens of megabytes, so this leaves room for several runs at
// once.
const shmMinFree = 4 << 30

// shmInfo is what the daemon needs to know about /dev/shm.
type shmInfo struct {
	tmpfs bool   // /dev/shm is a tmpfs, so its files live in RAM
	free  uint64 // bytes a user other than root can still write
}

// shmHasRoom tells whether /dev/shm is a tmpfs with at least shmMinFree free.
func shmHasRoom(shm shmInfo) bool {
	return shm.tmpfs && shm.free >= shmMinFree
}

// sandboxHidesHostDev tells whether a harness's worker sandbox mounts its own
// /dev. Claude Code's bubblewrap sandbox does (--dev /dev, after its write
// binds), so a /dev/shm folder the daemon makes on the host is not there inside.
// Codex and agy are treated the same: their sandboxes are not checked for it.
func sandboxHidesHostDev(harness string) bool {
	return harness == "claude" || harness == "codex" || harness == "agy" || harness == "cursor"
}

// shmNow is the state of /dev/shm at the moment of the call. A worker start
// asks again, so a tmpfs that fills up moves the next worker to the disk folder.
func (d *Daemon) shmNow() shmInfo {
	if d.cfg.testShm != nil {
		return d.cfg.testShm()
	}
	return probeShm()
}

// workerCacheHome is the cache folder all workers of this machine share. Shared,
// so a new worker starts warm; the tools that keep a cache there expect several
// processes at once. It is in the state folder, so it survives a reboot.
func (d *Daemon) workerCacheHome() string {
	if d.cfg.WorkerCache != "" {
		return d.cfg.WorkerCache
	}
	if v := os.Getenv("AGENT_NET_WORKER_CACHE"); v != "" {
		return v
	}
	return filepath.Join(d.cfg.StateDir, workerCacheName)
}

// RemoveWorkerCache removes the workers' cache home from the state folder and
// says whether there was one. A folder the owner named with
// AGENT_NET_WORKER_CACHE is left alone: other programs may use it. Call only
// after the workers have stopped.
func RemoveWorkerCache(state string) (bool, error) {
	dir := filepath.Join(state, workerCacheName)
	if _, err := os.Lstat(dir); err != nil {
		return false, nil
	}
	return true, removeWorkerFolder(dir)
}

// namedWorkerTmp is the temp folder the owner or a test named, or "".
func (d *Daemon) namedWorkerTmp() string {
	if d.cfg.WorkerTmp != "" {
		return d.cfg.WorkerTmp
	}
	return os.Getenv("AGENT_NET_WORKER_TMPDIR")
}

// workerTmpFor is the temp folder of a worker: the RAM folder when /dev/shm has
// room and the worker sees it, else the disk folder. The OS wrapper and a
// sandbox with its own /dev do not see it.
func (d *Daemon) workerTmpFor(w *worker) string {
	if dir := d.namedWorkerTmp(); dir != "" {
		return dir
	}
	d.wmu.Lock()
	wrapped := protocol.OSSandboxWrapper(w.osSandbox) != ""
	d.wmu.Unlock()
	if !wrapped && !sandboxHidesHostDev(w.harness) && shmHasRoom(d.shmNow()) {
		return workerTmpShmDir
	}
	return workerTmpDiskDir
}

// userCacheFolder is the user's cache folder when a worker on goos must be able
// to write it, else "". Some tools on macOS ignore XDG_CACHE_HOME and use
// ~/Library/Caches, so a macOS worker may write it. On Linux XDG_CACHE_HOME is
// enough and the owner's own cache stays read-only.
func userCacheFolder(goos string) string {
	if goos != "darwin" {
		return ""
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return dir
}

// workerUserCacheFolder is userCacheFolder on this machine.
func workerUserCacheFolder() string { return userCacheFolder(runtime.GOOS) }
