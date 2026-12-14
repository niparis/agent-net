//go:build darwin

package daemon

import (
	"strings"
	"time"
)

// osProcessName reads the kernel process name without opening its command line.
func osProcessName(pid int) string {
	kp, gone := kinfoProc(pid)
	if kp == nil || gone {
		return ""
	}
	name := kp.Proc.P_comm[:]
	return strings.TrimRight(string(name), "\x00")
}

// procToken identifies one run of a process: its start time as `ps` prints
// it. A reused process ID has a different token. alive is false when the
// process is gone or is a zombie.
func procToken(pid int) (token string, alive bool) {
	if kp, gone := kinfoProc(pid); kp != nil {
		return startToken(kinfoStart(kp)), kp.Proc.P_stat != sZomb
	} else if gone {
		return "", false
	}
	start, err := ps("lstart", pid)
	if err != nil || start == "" {
		return "", false
	}
	state, _ := ps("stat", pid)
	return startToken(start), !strings.HasPrefix(state, "Z")
}

// procStartTime is when process pid started, to the second. It starts no
// process, so it is cheap enough for a check on every call.
func procStartTime(pid int) (time.Time, bool) {
	kp, _ := kinfoProc(pid)
	if kp == nil {
		return time.Time{}, false
	}
	return kinfoStarted(kp), true
}

// processHasTerminal says whether pid has a controlling terminal. A process
// without one cannot show a session to a person, so its mode is unknown.
func processHasTerminal(pid int) bool {
	if kp, _ := kinfoProc(pid); kp != nil {
		return kp.Eproc.Tdev > 0
	}
	return false
}
