//go:build linux

package daemon

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// osProcessName reads the kernel process name without opening its command line.
func osProcessName(pid int) string {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return ""
	}
	s := string(raw)
	open, close := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
	if open < 0 || close <= open {
		return ""
	}
	return s[open+1 : close]
}

// procStatFields returns the /proc/<pid>/stat fields after the command name.
// The command can hold spaces and parentheses, so the split starts at the last
// ')'. It returns nil when the process is gone or the line is malformed.
func procStatFields(pid int) []string {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return nil
	}
	s := string(raw)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return nil
	}
	return strings.Fields(s[i+1:])
}

// procToken identifies one run of a process: its start time in clock ticks
// since boot. A reused process ID has a different token. alive is false when
// the process is gone or is a zombie.
func procToken(pid int) (token string, alive bool) {
	f := procStatFields(pid) // state ppid pgrp session ... starttime is field 22 of the whole line
	if len(f) < 20 {
		return "", false
	}
	return f[19], f[0] != "Z" && f[0] != "X"
}

// procStartTime is when process pid started, to about a second.
func procStartTime(pid int) (time.Time, bool) {
	token, _ := procToken(pid)
	ticks, err := strconv.ParseUint(token, 10, 64)
	boot, ok := procBootTime()
	if err != nil || !ok {
		return time.Time{}, false
	}
	return boot.Add(time.Duration(ticks) * (time.Second / procClockTicks)), true
}

// processHasTerminal says whether pid has a controlling terminal. A process
// without one cannot show a session to a person, so its mode is unknown.
func processHasTerminal(pid int) bool {
	// Fields after the command: state, ppid, pgrp, session, tty_nr.
	f := procStatFields(pid)
	if len(f) < 5 {
		return false
	}
	tty, err := strconv.ParseInt(f[4], 10, 64)
	return err == nil && tty != 0
}
