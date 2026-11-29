//go:build darwin

package daemon

import (
	"errors"
	"time"

	"golang.org/x/sys/unix"
)

// On macOS the process reads ask the kernel with sysctl first. sysctl needs no
// fork, and it works inside a sandbox-exec profile, where the setuid /bin/ps
// cannot start. ps stays as the fallback when the kernel refuses a read.

// sZomb is SZOMB of <sys/proc.h>: the process has ended and waits for its
// parent.
const sZomb = 5

// kinfoProc returns the kernel's record of process pid. When there is no
// record, gone tells whether the process does not exist, so that no ps
// fallback is started for it.
func kinfoProc(pid int) (kp *unix.KinfoProc, gone bool) {
	if pid < 0 {
		return nil, true
	}
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err == nil && int(kp.Proc.P_pid) == pid {
		return kp, false
	}
	return nil, errors.Is(unix.Kill(pid, 0), unix.ESRCH)
}

// kinfoStart is the start time of a process in the words `ps -o lstart=` uses
// in the C locale. Tokens that an older daemon read with ps and saved still
// compare equal.
func kinfoStart(kp *unix.KinfoProc) string {
	return kinfoStarted(kp).Local().Format(psStartLayout)
}

// kinfoStarted is the start time of a process, to the second like lstart.
func kinfoStarted(kp *unix.KinfoProc) time.Time {
	return time.Unix(kp.Proc.P_starttime.Sec, 0)
}
