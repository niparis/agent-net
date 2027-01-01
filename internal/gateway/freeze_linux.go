//go:build linux

package gateway

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func freezeSystemStats() (ioPressure, memPressure string) {
	return readPSI("/proc/pressure/io"), readPSI("/proc/pressure/memory")
}

func freezeSelfStatsSnapshot() (freezeSelfStats, bool) {
	s := readFreezeSelfStatsFrom("/proc/self/stat", "/proc/self/status", "/proc/self/io", "/proc/self/cgroup", "/sys/fs/cgroup")
	ok := s.hasMajflt || s.hasSwap || s.hasReadBytes || s.io.hasSome || s.io.hasFull || s.mem.hasSome || s.mem.hasFull || s.cpu.hasSome || s.cpu.hasFull
	return s, ok
}

func readFreezeSelfStatsFrom(statPath, statusPath, ioPath, procCGPath, cgroupRoot string) freezeSelfStats {
	var s freezeSelfStats
	if raw, err := os.ReadFile(statPath); err == nil {
		s.majflt, s.hasMajflt = parseProcStatMajflt(string(raw))
	}
	if raw, err := os.ReadFile(statusPath); err == nil {
		s.swapBytes, s.hasSwap = parseProcStatusSwap(string(raw))
	}
	if raw, err := os.ReadFile(ioPath); err == nil {
		s.readBytes, s.hasReadBytes = parseProcIOReadBytes(string(raw))
	}
	if cg := cgroupDirFromProc(procCGPath, cgroupRoot); cg != "" {
		if raw, err := os.ReadFile(filepath.Join(cg, "io.pressure")); err == nil {
			s.io = parsePSITotal(string(raw))
		}
		if raw, err := os.ReadFile(filepath.Join(cg, "memory.pressure")); err == nil {
			s.mem = parsePSITotal(string(raw))
		}
		if raw, err := os.ReadFile(filepath.Join(cg, "cpu.pressure")); err == nil {
			s.cpu = parsePSITotal(string(raw))
		}
	}
	return s
}

func parseProcStatMajflt(raw string) (uint64, bool) {
	i := strings.LastIndexByte(raw, ')')
	if i < 0 || i+1 >= len(raw) {
		return 0, false
	}
	fields := strings.Fields(raw[i+1:])
	// After "(comm)", fields[0] is state (field 3) and fields[9] is majflt (field 12).
	if len(fields) <= 9 {
		return 0, false
	}
	v, err := strconv.ParseUint(fields[9], 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func parseProcStatusSwap(raw string) (uint64, bool) {
	for _, line := range strings.Split(raw, "\n") {
		rest, ok := strings.CutPrefix(line, "VmSwap:")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return 0, false
		}
		kib, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return 0, false
		}
		return kib * 1024, true
	}
	return 0, false
}

func parseProcIOReadBytes(raw string) (uint64, bool) {
	for _, line := range strings.Split(raw, "\n") {
		rest, ok := strings.CutPrefix(line, "read_bytes:")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return 0, false
		}
		v, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return 0, false
		}
		return v, true
	}
	return 0, false
}

func cgroupDirFromProc(procCgroupPath, cgroupRoot string) string {
	raw, err := os.ReadFile(procCgroupPath)
	if err != nil {
		return ""
	}
	root := filepath.Clean(cgroupRoot)
	for _, line := range strings.Split(string(raw), "\n") {
		rel, ok := strings.CutPrefix(strings.TrimSpace(line), "0::")
		if !ok || !strings.HasPrefix(rel, "/") {
			continue
		}
		full := filepath.Join(root, filepath.Clean(rel))
		if full != root && !strings.HasPrefix(full, root+string(filepath.Separator)) {
			return ""
		}
		return full
	}
	return ""
}

func parsePSITotal(raw string) freezePressureTotal {
	var out freezePressureTotal
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		var isSome, isFull bool
		switch {
		case strings.HasPrefix(line, "some "):
			isSome = true
		case strings.HasPrefix(line, "full "):
			isFull = true
		default:
			continue
		}
		for _, f := range strings.Fields(line) {
			val, ok := strings.CutPrefix(f, "total=")
			if !ok {
				continue
			}
			usec, err := strconv.ParseUint(val, 10, 64)
			if err != nil {
				break
			}
			if isSome {
				out.hasSome = true
				out.someUsec = usec
			} else if isFull {
				out.hasFull = true
				out.fullUsec = usec
			}
			break
		}
	}
	return out
}

func readPSI(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var lines []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "some ") || strings.HasPrefix(line, "full ") {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "; ")
}
