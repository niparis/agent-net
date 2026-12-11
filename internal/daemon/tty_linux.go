//go:build linux

package daemon

import (
	"os"
	"strconv"
	"strings"
)

// processHasTerminal says whether pid has a controlling terminal. A process
// without one cannot show a session to a person, so its mode is unknown.
func processHasTerminal(pid int) bool {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	s := string(raw)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return false
	}
	// Fields after the command: state, ppid, pgrp, session, tty_nr.
	f := strings.Fields(s[i+1:])
	if len(f) < 5 {
		return false
	}
	tty, err := strconv.ParseInt(f[4], 10, 64)
	return err == nil && tty != 0
}
