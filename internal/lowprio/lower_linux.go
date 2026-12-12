package lowprio

import (
	"syscall"
	"testing"
)

const (
	ioprioWhoProcess = 1
	ioprioWhoPgrp    = 2
	// The idle class: disk time only when nothing else wants the disk.
	ioprioIdle = 3 << 13
)

func argv(bin string, args []string) (string, []string) { return bin, args }

func lowerPlatform(pid int, leader bool) {
	who := ioprioWhoProcess
	if leader {
		who = ioprioWhoPgrp
	}
	_, _, _ = syscall.Syscall(syscall.SYS_IOPRIO_SET, uintptr(who), uintptr(pid), ioprioIdle)
	// Tests must not change the real user's systemd.
	if !testing.Testing() {
		moveToSlice(pid)
	}
}
