package daemon

import (
	"strconv"
	"strings"
	"sync"
)

var (
	processEnvironMu sync.RWMutex
	processEnvironFn = osProcessEnviron
)

// processEnviron returns the environment of a process. Tests replace it through
// setProcessEnviron or swapProcessEnviron so concurrent daemon goroutines do
// not race with test setup or teardown.
func processEnviron(pid int) []string {
	processEnvironMu.RLock()
	fn := processEnvironFn
	processEnvironMu.RUnlock()
	return fn(pid)
}

// setProcessEnviron replaces the process environment reader and returns the
// previous one.
func setProcessEnviron(fn func(int) []string) func(int) []string {
	processEnvironMu.Lock()
	old := processEnvironFn
	processEnvironFn = fn
	processEnvironMu.Unlock()
	return old
}

// swapProcessEnviron replaces the process environment reader with build(old)
// and returns old. Running build under the write lock ensures a wrapper that
// delegates to old cannot race with concurrent readers.
func swapProcessEnviron(build func(old func(int) []string) func(int) []string) func(int) []string {
	processEnvironMu.Lock()
	old := processEnvironFn
	processEnvironFn = build(old)
	processEnvironMu.Unlock()
	return old
}

// processArgs and processParentPID are replaceable so process-tree discovery
// can be tested without depending on the test process's real ancestors.
var processArgs = osProcessArgs
var processParentPID = parentPID

// processList lists the processes that can be looked at.
var processList = osProcessList

// processTable is replaceable so tests only inspect their own processes.
var processTable = readProcTable

// processCWDs reads the working directory of each process in pids. A process
// that is gone, or that this user may not look at, is left out. It is
// replaceable so tests never read the real machine.
var processCWDs = osProcessCWDs

// parseLsofCWD reads the output of `lsof -a -d cwd -Fpn`: a "p<pid>" line, then
// an "n<path>" line for that process.
func parseLsofCWD(out []byte) map[int]string {
	res := map[int]string{}
	pid := 0
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		switch line[0] {
		case 'p':
			n, err := strconv.Atoi(line[1:])
			if err != nil {
				n = 0
			}
			pid = n
		case 'n':
			if pid > 0 {
				res[pid] = line[1:]
			}
		}
	}
	return res
}

// parseLsofPaths reads the output of `lsof -n -P -Fpn`, returning unique
// absolute paths and whether targetPID appeared in the output.
func parseLsofPaths(out []byte, targetPID int) ([]string, bool) {
	seen := make(map[string]struct{})
	pid := 0
	sawTarget := false
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		switch line[0] {
		case 'p':
			n, err := strconv.Atoi(line[1:])
			if err != nil {
				n = 0
			}
			pid = n
			if pid == targetPID && targetPID > 0 {
				sawTarget = true
			}
		case 'n':
			if pid > 0 && strings.HasPrefix(line[1:], "/") {
				seen[line[1:]] = struct{}{}
			}
		}
	}
	paths := make([]string, 0, len(seen))
	for p := range seen {
		paths = append(paths, p)
	}
	return paths, sawTarget
}

// processEnvVar reads one variable of a process's environment. It returns ""
// when the process is not ours or the variable is not set.
func processEnvVar(pid int, key string) string {
	prefix := key + "="
	for _, kv := range processEnviron(pid) {
		if strings.HasPrefix(kv, prefix) {
			return kv[len(prefix):]
		}
	}
	return ""
}

// parseProcArgs2Argv returns the argument strings in kern.procargs2's buffer.
func parseProcArgs2Argv(buf []byte) []string {
	if len(buf) < 4 {
		return nil
	}
	argc := int(uint32(buf[0]) | uint32(buf[1])<<8 | uint32(buf[2])<<16 | uint32(buf[3])<<24)
	rest := buf[4:]
	next := func() (string, bool) {
		for i, b := range rest {
			if b == 0 {
				s := string(rest[:i])
				rest = rest[i+1:]
				return s, true
			}
		}
		if len(rest) > 0 {
			s := string(rest)
			rest = nil
			return s, true
		}
		return "", false
	}
	if _, ok := next(); !ok { // executable path
		return nil
	}
	for len(rest) > 0 && rest[0] == 0 { // padding
		rest = rest[1:]
	}
	args := make([]string, 0, argc)
	for i := 0; i < argc; i++ {
		arg, ok := next()
		if !ok {
			return nil
		}
		args = append(args, arg)
	}
	return args
}

// parseProcArgs2 returns the environment strings ("KEY=value") in the buffer
// that macOS gives for sysctl kern.procargs2.<pid>. The layout is:
//
//	int32  argc (native byte order, little endian on every Mac)
//	string the executable path, NUL ended
//	NULs   padding
//	argc   argument strings, each NUL ended
//	rest   environment strings, each NUL ended; an empty string ends the list
//
// Values may hold spaces and any other byte except NUL, so the strings are cut
// at NUL and never split on anything else.
func parseProcArgs2(buf []byte) []string {
	if len(buf) < 4 {
		return nil
	}
	argc := int(uint32(buf[0]) | uint32(buf[1])<<8 | uint32(buf[2])<<16 | uint32(buf[3])<<24)
	rest := buf[4:]
	next := func() (string, bool) { // one NUL ended string
		for i, b := range rest {
			if b == 0 {
				s := string(rest[:i])
				rest = rest[i+1:]
				return s, true
			}
		}
		if len(rest) > 0 { // the kernel may cut the last string
			s := string(rest)
			rest = nil
			return s, true
		}
		return "", false
	}
	if _, ok := next(); !ok { // executable path
		return nil
	}
	for len(rest) > 0 && rest[0] == 0 { // padding
		rest = rest[1:]
	}
	for i := 0; i < argc; i++ {
		if _, ok := next(); !ok {
			return nil
		}
	}
	var env []string
	for {
		s, ok := next()
		if !ok || s == "" {
			break
		}
		if strings.Contains(s, "=") {
			env = append(env, s)
		}
	}
	return env
}
