package gateway

import (
	"sync"
	"testing"
	"unsafe"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// slowSyncVFS is the default SQLite VFS with a hook in front of every fsync, so
// a test can make the disk slow or stuck for the files under one folder.
const slowSyncVFS = "slowsync"

var slowSync struct {
	once sync.Once
	base uintptr

	mu      sync.Mutex
	names   map[uintptr]string  // open file -> its path
	syncs   map[uintptr]uintptr // wrapped io methods -> the real xSync
	methods map[uintptr]uintptr // real io methods -> wrapped copy
	hooks   map[string]func(path string)
}

// onSync makes hook run before every fsync of a file under dir, on the thread
// that asked for it. A hook that blocks makes that fsync block.
func onSync(t testing.TB, dir string, hook func(path string)) {
	t.Helper()
	slowSync.once.Do(registerSlowSync)
	set := func(h func(string)) {
		slowSync.mu.Lock()
		defer slowSync.mu.Unlock()
		if h == nil {
			delete(slowSync.hooks, dir)
		} else {
			slowSync.hooks[dir] = h
		}
	}
	set(hook)
	t.Cleanup(func() { set(nil) })
}

// cfunc turns a Go function into the function pointer the translated SQLite
// code calls.
func cfunc[F any](f F) uintptr {
	return *(*uintptr)(unsafe.Pointer(&struct{ f F }{f}))
}

func gofunc[F any](p uintptr) F {
	return *(*F)(unsafe.Pointer(&struct{ p uintptr }{p}))
}

// cptr reads C memory, which the Go collector does not move.
func cptr[T any](p uintptr) *T {
	return (*T)(*(*unsafe.Pointer)(unsafe.Pointer(&p)))
}

func registerSlowSync() {
	slowSync.names = map[uintptr]string{}
	slowSync.syncs = map[uintptr]uintptr{}
	slowSync.methods = map[uintptr]uintptr{}
	slowSync.hooks = map[string]func(string){}
	tls := libc.NewTLS()
	slowSync.base = sqlite3.Xsqlite3_vfs_find(tls, 0)
	name, err := libc.CString(slowSyncVFS)
	if err != nil {
		panic(err)
	}
	vfs := libc.Xmalloc(tls, libc.Tsize_t(unsafe.Sizeof(sqlite3.Tsqlite3_vfs{})))
	*cptr[sqlite3.Tsqlite3_vfs](vfs) = *cptr[sqlite3.Tsqlite3_vfs](slowSync.base)
	cptr[sqlite3.Tsqlite3_vfs](vfs).FzName = name
	cptr[sqlite3.Tsqlite3_vfs](vfs).FpNext = 0
	cptr[sqlite3.Tsqlite3_vfs](vfs).FxOpen = cfunc(slowOpen)
	if rc := sqlite3.Xsqlite3_vfs_register(tls, vfs, 0); rc != sqlite3.SQLITE_OK {
		panic(rc)
	}
}

type xOpenFunc = func(*libc.TLS, uintptr, uintptr, uintptr, int32, uintptr) int32
type xSyncFunc = func(*libc.TLS, uintptr, int32) int32

func slowOpen(tls *libc.TLS, _, zName, pFile uintptr, flags int32, pOutFlags uintptr) int32 {
	base := cptr[sqlite3.Tsqlite3_vfs](slowSync.base)
	rc := gofunc[xOpenFunc](base.FxOpen)(tls, slowSync.base, zName, pFile, flags, pOutFlags)
	file := cptr[sqlite3.Tsqlite3_file](pFile)
	if rc != sqlite3.SQLITE_OK || file.FpMethods == 0 || zName == 0 {
		return rc
	}
	slowSync.mu.Lock()
	defer slowSync.mu.Unlock()
	wrapped, ok := slowSync.methods[file.FpMethods]
	if !ok {
		wrapped = libc.Xmalloc(tls, libc.Tsize_t(unsafe.Sizeof(sqlite3.Tsqlite3_io_methods{})))
		*cptr[sqlite3.Tsqlite3_io_methods](wrapped) = *cptr[sqlite3.Tsqlite3_io_methods](file.FpMethods)
		slowSync.syncs[wrapped] = cptr[sqlite3.Tsqlite3_io_methods](wrapped).FxSync
		cptr[sqlite3.Tsqlite3_io_methods](wrapped).FxSync = cfunc(slowFileSync)
		slowSync.methods[file.FpMethods] = wrapped
	}
	file.FpMethods = wrapped
	slowSync.names[pFile] = libc.GoString(zName)
	return rc
}

func slowFileSync(tls *libc.TLS, pFile uintptr, flags int32) int32 {
	slowSync.mu.Lock()
	real := slowSync.syncs[cptr[sqlite3.Tsqlite3_file](pFile).FpMethods]
	path := slowSync.names[pFile]
	var hook func(string)
	for dir, h := range slowSync.hooks {
		if len(path) > len(dir) && path[:len(dir)] == dir {
			hook = h
		}
	}
	slowSync.mu.Unlock()
	if hook != nil {
		hook(path)
	}
	return gofunc[xSyncFunc](real)(tls, pFile, flags)
}
