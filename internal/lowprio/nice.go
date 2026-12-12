package lowprio

import (
	"runtime"
	"syscall"
)

// NiceOf returns the nice value of a process (0 is the calling process).
func NiceOf(pid int) (int, error) {
	v, err := syscall.Getpriority(syscall.PRIO_PROCESS, pid)
	// The Linux system call returns 20 - nice, so that it is never negative.
	if err == nil && runtime.GOOS == "linux" {
		v = 20 - v
	}
	return v, err
}
