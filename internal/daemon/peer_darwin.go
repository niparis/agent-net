//go:build darwin

package daemon

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	solLocal     = 0     // SOL_LOCAL
	localPeerPID = 0x002 // LOCAL_PEERPID
)

// peerPID returns the PID of the process on the other end (LOCAL_PEERPID).
func peerPID(c net.Conn) (int, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return 0, errors.New("not a unix connection")
	}
	rc, err := uc.SyscallConn()
	if err != nil {
		return 0, err
	}
	var pid int
	var serr error
	if err := rc.Control(func(fd uintptr) {
		pid, serr = syscall.GetsockoptInt(int(fd), solLocal, localPeerPID)
	}); err != nil {
		return 0, err
	}
	return pid, serr
}

// ps reads one field of process pid with the ps program, the fallback when
// sysctl refuses. The C locale keeps lstart in the words kinfoStart writes.
func ps(field string, pid int) (string, error) {
	cmd := exec.Command("ps", "-o", field+"=", "-p", strconv.Itoa(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func parentPID(pid int) (int, error) {
	if kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid); err == nil {
		return int(kp.Eproc.Ppid), nil
	}
	s, err := ps("ppid", pid)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(s)
}

func procCmdline(pid int) string {
	if args := osProcessArgs(pid); len(args) > 0 {
		return strings.Join(args, " ")
	}
	s, _ := ps("command", pid)
	return s
}

// procExe returns the path of the process executable, or "".
func procExe(pid int) string {
	if raw, err := unix.SysctlRaw("kern.procargs2", pid); err == nil {
		if exe := parseProcArgs2Exe(raw); exe != "" {
			return exe
		}
	}
	s, _ := ps("comm", pid)
	return s
}
