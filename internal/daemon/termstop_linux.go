package daemon

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// blockTerminalStops blocks SIGTTIN and SIGTTOU on the calling thread and
// returns what puts its mask back.
func blockTerminalStops() (func(), error) {
	var set, old unix.Sigset_t
	// Both are below 32, so they are in the first word on every architecture.
	set.Val[0] = 1<<(syscall.SIGTTIN-1) | 1<<(syscall.SIGTTOU-1)
	if err := unix.PthreadSigmask(unix.SIG_BLOCK, &set, &old); err != nil {
		return nil, err
	}
	return func() { _ = unix.PthreadSigmask(unix.SIG_SETMASK, &old, nil) }, nil
}
