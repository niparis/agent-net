//go:build darwin

package daemon

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// readProcView reads what process pid is: its owner, parent, command line and
// start time. It returns os.ErrNotExist when there is no such process. The
// kernel gives all but the resident size, which `ps` adds when it can run. The
// token then comes from the same read as procToken's.
func readProcView(pid int) (procView, error) {
	kp, gone := kinfoProc(pid)
	if gone {
		return procView{PID: pid}, os.ErrNotExist
	}
	if kp == nil {
		return readProcViewPS(pid)
	}
	v := procView{PID: pid, PPID: int(kp.Eproc.Ppid), Zombie: kp.Proc.P_stat == sZomb}
	v.UID = int(kp.Eproc.Ucred.Uid) // the effective user, as ps prints it
	v.EUID = v.UID
	v.Token = startToken(kinfoStart(kp))
	v.Started = kinfoStarted(kp).UTC()
	if v.Command = procCmdline(pid); v.Command == "" {
		v.Command = "[unknown]"
	}
	if rss, err := ps("rss", pid); err == nil {
		v.RSSKB, _ = strconv.ParseInt(rss, 10, 64)
	}
	return v, nil
}

// readProcViewPS is readProcView from `ps` alone, for a process the kernel
// does not describe to sysctl.
func readProcViewPS(pid int) (procView, error) {
	v := procView{PID: pid}
	// lstart has spaces, so it is read on its own line.
	cmd := exec.Command("ps", "-ww", "-o", "uid=,ppid=,stat=,lstart=,rss=", "-p", strconv.Itoa(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	line := strings.TrimSpace(string(out))
	if err != nil || line == "" {
		return v, os.ErrNotExist
	}
	f := strings.Fields(line)
	if len(f) < 9 { // uid ppid stat, the five words of lstart, and rss
		return v, errors.New("bad ps output")
	}
	if v.UID, err = strconv.Atoi(f[0]); err != nil {
		return v, err
	}
	v.EUID = v.UID // ps prints the effective user
	if v.PPID, err = strconv.Atoi(f[1]); err != nil {
		return v, err
	}
	v.Zombie = strings.HasPrefix(f[2], "Z")
	start := startToken(strings.Join(f[3:8], " "))
	v.Token = start
	if t, err := time.ParseInLocation(psStartLayout, start, time.Local); err == nil {
		v.Started = t.UTC()
	}
	v.RSSKB, _ = strconv.ParseInt(f[8], 10, 64)
	command, _ := exec.Command("ps", "-ww", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	v.Command = strings.TrimSpace(string(command))
	if v.Command == "" {
		v.Command = "[unknown]"
	}
	return v, nil
}

// readProcTable reads every process with one `ps` call, so a list of processes
// starts no process per process.
func readProcTable() (map[int]procView, error) {
	cmd := exec.Command("ps", "-A", "-ww", "-o", psTableFormat)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	table := map[int]procView{}
	for _, line := range strings.Split(string(out), "\n") {
		if v, ok := parsePSLine(line); ok {
			table[v.PID] = v
		}
	}
	return table, nil
}
