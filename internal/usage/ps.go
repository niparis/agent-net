package usage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// cmdFunc runs a program and returns its output. Tests replace it.
type cmdFunc func(ctx context.Context, name string, args ...string) ([]byte, error)

func runCmd(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).Output()
}

// psReader reads processes with ps, whole-machine CPU and load with iostat,
// and memory totals with sysctl and vm_stat. It is the macOS reader (the
// program is built without cgo, so it cannot call the Mach API that Activity
// Monitor uses).
//
// Whole-machine CPU % and its user/sys/idle split come from the second data
// line of "iostat -n 0 -C -c 2 -w 1" (a 1-second interval, never the boot
// average on the first line). That includes kernel time and short-lived
// processes. When iostat fails or returns fewer than two data lines, the
// sampler falls back to summing live ps process times and sysctl supplies load.
//
// Per-process and tree CPU time come from the "time" column of ps, which has a
// resolution of 10 ms. It counts only processes that are alive across two
// samples, so tree CPU % still misses short-lived child processes. See
// docs/reference.md.
type psReader struct {
	run   cmdFunc
	cores int
	total uint64
	// Load and memory change slowly and each costs a process start, so they
	// are read on every slowEvery-th sample and kept in between.
	n    int
	load [3]float64
	used uint64
	swap [2]uint64 // used, total
}

const slowEvery = 4

func newPSReader() *psReader { return &psReader{run: runCmd} }

func (r *psReader) Read(ctx context.Context) (Snapshot, error) {
	snap := Snapshot{At: time.Now(), Procs: map[int]Proc{}}
	out, err := r.run(ctx, "ps", "-A", "-o", "pid=,ppid=,rss=,time=,comm=")
	if err != nil {
		return snap, fmt.Errorf("ps: %w", err)
	}
	snap.Procs = parsePS(out)
	if len(snap.Procs) == 0 {
		return snap, errors.New("ps listed no process")
	}
	// The core count and the memory size do not change.
	if r.cores == 0 {
		r.cores = r.sysctlInt(ctx, "hw.ncpu")
		if r.cores <= 0 {
			r.cores = runtime.NumCPU()
		}
	}
	if r.total == 0 {
		r.total = uint64(r.sysctlInt(ctx, "hw.memsize"))
	}
	snap.M.Cores, snap.M.MemTotal = r.cores, r.total
	haveIOStat := false
	if out, err := r.run(ctx, "iostat", "-n", "0", "-C", "-c", "2", "-w", "1"); err == nil {
		if pct, split, load, ok := parseIOStat(out); ok {
			snap.M.CPUPct = pct
			snap.M.HaveCPUPct = true
			snap.M.Split = split
			snap.M.HaveSplit = true
			r.load = load
			haveIOStat = true
		}
	}
	if r.n%slowEvery == 0 {
		if !haveIOStat {
			if out, err := r.run(ctx, "sysctl", "-n", "vm.loadavg"); err == nil {
				r.load = parseLoadavg(string(out))
			}
		}
		if out, err := r.run(ctx, "vm_stat"); err == nil {
			r.used = parseVMStat(string(out))
		}
		if out, err := r.run(ctx, "sysctl", "-n", "vm.swapusage"); err == nil {
			r.swap[0], r.swap[1] = parseSwapUsage(string(out))
		}
	}
	r.n++
	snap.M.Load, snap.M.MemUsed = r.load, r.used
	snap.M.SwapUsed, snap.M.SwapTotal = r.swap[0], r.swap[1]
	return snap, nil
}

func (r *psReader) sysctlInt(ctx context.Context, name string) int {
	out, err := r.run(ctx, "sysctl", "-n", name)
	if err != nil {
		return 0
	}
	v, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	return int(v)
}

// parsePS reads the output of: ps -A -o pid=,ppid=,rss=,time=,comm=
// The program name is last because on macOS it is a path that may hold spaces.
func parsePS(out []byte) map[int]Proc {
	procs := map[int]Proc{}
	for _, line := range bytes.Split(out, []byte("\n")) {
		f := strings.Fields(string(line))
		if len(f) < 5 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		rssKB, err3 := strconv.ParseUint(f[2], 10, 64)
		cpu, ok := parseCPUTime(f[3])
		if err1 != nil || err2 != nil || err3 != nil || !ok {
			continue
		}
		// Everything after the fourth field is the program path. Fields()
		// collapsed its spaces, which is fine for a short name.
		comm := strings.Join(f[4:], " ")
		procs[pid] = Proc{PID: pid, PPID: ppid, CPU: cpu, RSS: rssKB * 1024, Comm: filepath.Base(comm)}
	}
	return procs
}

// parseCPUTime reads the CPU time column of ps: [[d-]hh:]mm:ss[.ff].
func parseCPUTime(s string) (float64, bool) {
	days := 0.0
	if i := strings.IndexByte(s, '-'); i >= 0 {
		d, err := strconv.Atoi(s[:i])
		if err != nil {
			return 0, false
		}
		days, s = float64(d), s[i+1:]
	}
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	total := 0.0
	for _, p := range parts {
		v, err := strconv.ParseFloat(p, 64)
		if err != nil || v < 0 {
			return 0, false
		}
		total = total*60 + v
	}
	return days*86400 + total, true
}

// parseIOStat reads the output of: iostat -n 0 -C -c 2 -w 1
//
//	     cpu    load average
//	us sy id   1m   5m   15m
//	28 15 57  160.50 158.47 138.82
//	34 30 36  160.50 158.47 138.82
//
// The first numeric line is the average since boot and is never used. At least
// two numeric lines must be present; the last one gives the 1-second interval.
func parseIOStat(out []byte) (pct float64, split CPUSplit, load [3]float64, ok bool) {
	var last [6]float64
	rows := 0
	for _, line := range bytes.Split(out, []byte("\n")) {
		f := strings.Fields(string(line))
		if len(f) != 6 {
			continue
		}
		var vals [6]float64
		valid := true
		for i := 0; i < 6; i++ {
			v, err := strconv.ParseFloat(f[i], 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
				valid = false
				break
			}
			vals[i] = v
		}
		if !valid {
			continue
		}
		if vals[0] > 100 || vals[1] > 100 || vals[2] > 100 || vals[0]+vals[1]+vals[2] == 0 {
			continue
		}
		last = vals
		rows++
	}
	if rows < 2 {
		return 0, CPUSplit{}, [3]float64{}, false
	}
	pct = clamp(100-last[2], 0, 100)
	split = CPUSplit{
		User: clamp(last[0], 0, 100),
		Sys:  clamp(last[1], 0, 100),
		Idle: clamp(last[2], 0, 100),
	}
	load = [3]float64{last[3], last[4], last[5]}
	return pct, split, load, true
}

// parseLoadavg reads the output of: sysctl -n vm.loadavg  ("{ 1.52 1.60 1.70 }").
func parseLoadavg(s string) [3]float64 {
	var l [3]float64
	f := strings.Fields(strings.Trim(strings.TrimSpace(s), "{}"))
	for i := 0; i < 3 && i < len(f); i++ {
		l[i], _ = strconv.ParseFloat(f[i], 64)
	}
	return l
}

// parseVMStat returns the memory in use in bytes, the way Activity Monitor
// counts it: app memory (anonymous pages minus purgeable ones) plus wired
// memory plus the memory the compressor occupies. File cache is not counted.
// It returns 0 when the output has none of these lines.
func parseVMStat(s string) uint64 {
	page := uint64(4096)
	vals := map[string]uint64{}
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(line, "Mach Virtual Memory Statistics") {
			if i := strings.Index(line, "page size of "); i >= 0 {
				if f := strings.Fields(line[i+len("page size of "):]); len(f) > 0 {
					if v, err := strconv.ParseUint(f[0], 10, 64); err == nil && v > 0 {
						page = v
					}
				}
			}
			continue
		}
		i := strings.LastIndexByte(line, ':')
		if i < 0 {
			continue
		}
		v, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(line[i+1:]), "."), 10, 64)
		if err != nil {
			continue
		}
		vals[strings.Trim(strings.TrimSpace(line[:i]), `"`)] = v
	}
	anon, hasAnon := vals["Anonymous pages"]
	wired := vals["Pages wired down"]
	comp := vals["Pages occupied by compressor"]
	var pages uint64
	if hasAnon {
		app := anon
		if p := vals["Pages purgeable"]; p < app {
			app -= p
		}
		pages = app + wired + comp
	} else if a, ok := vals["Pages active"]; ok {
		// Older macOS has no anonymous page count.
		pages = a + wired + comp
	} else {
		return 0
	}
	return pages * page
}

// Args runs ps once for the wanted processes.
func (r *psReader) Args(ctx context.Context, pids []int) map[int]string {
	out := map[int]string{}
	if len(pids) == 0 {
		return out
	}
	ids := make([]string, len(pids))
	for i, p := range pids {
		ids[i] = strconv.Itoa(p)
	}
	b, err := r.run(ctx, "ps", "-ww", "-p", strings.Join(ids, ","), "-o", "pid=,args=")
	if err != nil && len(b) == 0 {
		return out
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		i := strings.IndexByte(line, ' ')
		if i < 0 {
			continue
		}
		if pid, err := strconv.Atoi(line[:i]); err == nil {
			out[pid] = strings.TrimSpace(line[i+1:])
		}
	}
	return out
}

// parseSwapUsage reads the output of: sysctl -n vm.swapusage
// ("total = 2048.00M  used = 1024.50M  free = 1023.50M  (encrypted)").
// It returns used and total in bytes, or 0 and 0 when it cannot read them.
func parseSwapUsage(s string) (used, total uint64) {
	f := strings.Fields(s)
	read := func(key string) uint64 {
		for i := 0; i+2 < len(f); i++ {
			if f[i] != key || f[i+1] != "=" {
				continue
			}
			v := f[i+2]
			mult := 1.0
			if n := len(v); n > 0 {
				switch v[n-1] {
				case 'K':
					mult, v = 1<<10, v[:n-1]
				case 'M':
					mult, v = 1<<20, v[:n-1]
				case 'G':
					mult, v = 1<<30, v[:n-1]
				}
			}
			x, err := strconv.ParseFloat(v, 64)
			if err != nil || x < 0 {
				return 0
			}
			return uint64(x * mult)
		}
		return 0
	}
	return read("used"), read("total")
}

// Elapsed runs ps once for the wanted processes and returns how long each has
// run (the etime column: [[dd-]hh:]mm:ss).
func (r *psReader) Elapsed(ctx context.Context, pids []int) map[int]time.Duration {
	out := map[int]time.Duration{}
	if len(pids) == 0 {
		return out
	}
	ids := make([]string, len(pids))
	for i, p := range pids {
		ids[i] = strconv.Itoa(p)
	}
	b, err := r.run(ctx, "ps", "-p", strings.Join(ids, ","), "-o", "pid=,etime=")
	if err != nil && len(b) == 0 {
		return out
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		pid, err := strconv.Atoi(f[0])
		secs, ok := parseCPUTime(f[1])
		if err == nil && ok {
			out[pid] = time.Duration(secs * float64(time.Second))
		}
	}
	return out
}
