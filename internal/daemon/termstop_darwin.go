package daemon

import (
	"syscall"
	"unsafe"
)

// The `how` values of Darwin's pthread_sigmask, which x/sys/unix does not wrap.
const (
	darwinSigBlock   = 1
	darwinSigSetMask = 3
)

// blockTerminalStops blocks SIGTTIN and SIGTTOU on the calling thread and
// returns what puts its mask back. A Darwin sigset_t is 32 bits.
func blockTerminalStops() (func(), error) {
	set := uint32(1<<(syscall.SIGTTIN-1) | 1<<(syscall.SIGTTOU-1))
	var old uint32
	if _, _, errno := syscall.RawSyscall(syscall.SYS___PTHREAD_SIGMASK, darwinSigBlock,
		uintptr(unsafe.Pointer(&set)), uintptr(unsafe.Pointer(&old))); errno != 0 {
		return nil, errno
	}
	return func() {
		_, _, _ = syscall.RawSyscall(syscall.SYS___PTHREAD_SIGMASK, darwinSigSetMask,
			uintptr(unsafe.Pointer(&old)), 0)
	}, nil
}
