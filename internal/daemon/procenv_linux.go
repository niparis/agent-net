//go:build linux

package daemon

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// osProcessEnviron reads a process's environment from /proc. It returns nil when
// the process is not ours or is gone.
func osProcessEnviron(pid int) []string {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/environ")
	if err != nil {
		return nil
	}
	var out []string
	for _, kv := range bytes.Split(raw, []byte{0}) {
		if len(kv) > 0 {
			out = append(out, string(kv))
		}
	}
	return out
}

// osProcessArgs reads a process's argument vector from /proc. It returns nil
// when the process is not ours or is gone.
func osProcessArgs(pid int) []string {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return nil
	}
	var out []string
	for _, arg := range bytes.Split(raw, []byte{0}) {
		if len(arg) > 0 {
			out = append(out, string(arg))
		}
	}
	return out
}

// osProcessList lists the process IDs in /proc.
func osProcessList() []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var out []int
	for _, e := range entries {
		if pid, err := strconv.Atoi(e.Name()); err == nil && pid > 1 {
			out = append(out, pid)
		}
	}
	return out
}

// osProcessCWDs reads the working directory of each process from /proc.
func osProcessCWDs(pids []int) map[int]string {
	res := make(map[int]string, len(pids))
	for _, pid := range pids {
		if cwd, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/cwd"); err == nil {
			res[pid] = cwd
		}
	}
	return res
}

// osProcessOpenPaths lists open file paths and executable paths of accessible
// processes by reading /proc/<pid>/fd and /proc/<pid>/exe. It fails if the
// current process's own /proc/<pid>/fd cannot be read.
func osProcessOpenPaths() ([]string, error) {
	pids := osProcessList()
	if len(pids) == 0 {
		return nil, errors.New("cannot list processes")
	}
	self := os.Getpid()
	if _, err := os.ReadDir("/proc/" + strconv.Itoa(self) + "/fd"); err != nil {
		return nil, fmt.Errorf("cannot inspect open files: %w", err)
	}
	seen := make(map[string]struct{})
	add := func(p string) {
		p = strings.TrimSuffix(p, " (deleted)")
		if strings.HasPrefix(p, "/") {
			seen[p] = struct{}{}
		}
	}
	for _, pid := range pids {
		base := "/proc/" + strconv.Itoa(pid)
		if exe, err := os.Readlink(base + "/exe"); err == nil {
			add(exe)
		}
		entries, err := os.ReadDir(base + "/fd")
		if err != nil {
			continue
		}
		for _, e := range entries {
			if target, err := os.Readlink(base + "/fd/" + e.Name()); err == nil {
				add(target)
			}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	return out, nil
}
