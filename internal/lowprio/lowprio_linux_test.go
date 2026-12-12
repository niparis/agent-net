package lowprio

import (
	"syscall"
	"testing"
)

func TestLowerGivesTheIdleIOClass(t *testing.T) {
	SkipIfDenied(t)
	leader, child := startGroup(t)
	Lower(leader)
	for _, pid := range []int{leader, child} {
		got, _, errno := syscall.Syscall(syscall.SYS_IOPRIO_GET, ioprioWhoProcess, uintptr(pid), 0)
		if errno != 0 || got != ioprioIdle {
			t.Errorf("process %d has I/O priority %#x (%v), want the idle class %#x", pid, got, errno, ioprioIdle)
		}
	}
}
