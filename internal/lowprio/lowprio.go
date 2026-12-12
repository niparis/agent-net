// Package lowprio puts the heavy work agent-net starts (worker process trees,
// test suites) below everything else on the machine, so that the gateway and
// the daemon answer first. Every step is best effort: a machine that cannot
// take one still runs the work.
package lowprio

import "syscall"

// Nice is the CPU priority of that work.
const Nice = 19

// Argv returns the command to start instead of bin with args. It differs where
// the disk priority can only be set at the start (macOS).
func Argv(bin string, args []string) (string, []string) { return argv(bin, args) }

// Lower lowers a process that was just started. When it leads its process
// group, the whole group is lowered. What it starts later inherits this.
func Lower(pid int) {
	// 0 would lower the caller itself.
	if pid <= 1 {
		return
	}
	pgid, err := syscall.Getpgid(pid)
	leader := err == nil && pgid == pid
	which := syscall.PRIO_PROCESS
	if leader {
		which = syscall.PRIO_PGRP
	}
	_ = syscall.Setpriority(which, pid, Nice)
	lowerPlatform(pid, leader)
}
