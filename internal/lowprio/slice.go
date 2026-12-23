package lowprio

import (
	"bufio"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Slice is the systemd user slice of the heavy work. The "app-" prefix puts it
// inside app.slice, beside the service of the gateway, where the two weights
// are compared. Its unit file (SliceUnit) holds the weights and the memory
// limits.
const Slice = "app-agentnetworkers.slice"

// OOMScoreAdjust is the OOM score added to every worker process. A user
// service may raise a score but not lower it below 0, so the gateway, the
// daemon and journald are protected by raising the work above them, not by
// lowering them (decision 0242).
const OOMScoreAdjust = 500

// Memory limit of the slice, as a share of the physical memory (decisions
// 0242 and 0243). The slice may not swap and the kernel kills inside the slice
// above the max mark, so the work cannot push the machine into swap or the
// global OOM killer.
const memoryMaxPercent = 60

// stopTimeoutUSec is how long a stopped worker scope may take to die after
// SIGTERM, in microseconds. systemd then sends SIGKILL.
const stopTimeoutUSec = 10 * 1000000

// ErrNoUserSystemd says a worker could not be put in a scope: this machine has
// no user systemd that can take it.
var ErrNoUserSystemd = errors.New("no systemd user manager for the worker scope")

// initComm names the program of process 1.
var initComm = "/proc/1/comm"

// meminfoPath is where Linux lists the physical memory.
var meminfoPath = "/proc/meminfo"

// procRoot is the folder with one folder per process.
var procRoot = "/proc"

// allowSystemdInTests lets a test of the daemon reach the fake systemd tools it
// puts on PATH. No other test may change the real user's systemd.
var allowSystemdInTests bool

// ScopeName is the transient scope of the worker with this ID. It is a pure
// function of the ID, so a daemon that restarts finds the scope of a worker it
// adopts, and the end of a worker can stop it.
func ScopeName(workerID string) string {
	clean := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			return r
		}
		return '_'
	}, workerID)
	return "agent-net-worker-" + clean + ".scope"
}

// disabledInTests keeps a test from changing the real user's systemd.
func disabledInTests() bool { return testing.Testing() && !allowSystemdInTests }

// usesSystemd tells whether the user's systemd can take a process number. A
// sandbox with process numbers of its own (bwrap) is left alone: systemd would
// take a pid for another process, and process 1 is not systemd there.
func usesSystemd() bool {
	comm, err := os.ReadFile(initComm)
	return err == nil && strings.TrimSpace(string(comm)) == "systemd"
}

// Contain moves a worker process into a scope of its own in Slice, through
// the user's systemd. A nice value only ranks processes inside one cgroup, and
// the gateway has its own, so the scope is what makes the weights and the
// memory limits of the slice apply. The scope also keeps the worker's test
// processes out of the daemon's cgroup, where a daemon restart would leave
// them, and StopScope ends them all.
//
// A call moves a running process; systemd-run could only wrap the command,
// which would not reach a Claude session that another program started. What
// the process starts after the move is born in the scope. An error means the
// process stays where it is, and the work still runs.
func Contain(workerID string, pid int) error {
	if pid <= 1 || disabledInTests() {
		return nil
	}
	if !usesSystemd() {
		return ErrNoUserSystemd
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "busctl", "--user", "call",
		"org.freedesktop.systemd1", "/org/freedesktop/systemd1", "org.freedesktop.systemd1.Manager",
		"StartTransientUnit", "ssa(sv)a(sa(sv))", ScopeName(workerID), "fail",
		"4",
		"PIDs", "au", "1", strconv.Itoa(pid),
		"Slice", "s", Slice,
		"CollectMode", "s", "inactive-or-failed",
		"TimeoutStopUSec", "t", strconv.Itoa(stopTimeoutUSec),
		"0").CombinedOutput()
	if err != nil {
		return fmt.Errorf("start %s: %w: %s", ScopeName(workerID), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// StopScope ends every process in the scope of a worker, the ones that left
// its process group too. systemd sends SIGTERM, then SIGKILL after the stop
// timeout, so the call does not wait. A scope that is gone is no error.
func StopScope(workerID string) {
	if disabledInTests() || !usesSystemd() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, "systemctl", "--user", "stop", "--no-block", ScopeName(workerID)).Run()
}

// raiseOOMScore makes the process the kernel's first choice when the machine
// runs out of memory. Raising a score needs no privilege, and what the
// process starts inherits it. This works with or without systemd.
func raiseOOMScore(pid int) {
	_ = os.WriteFile(fmt.Sprintf("%s/%d/oom_score_adj", procRoot, pid), []byte(strconv.Itoa(OOMScoreAdjust)), 0o644)
}

// MemTotal is the physical memory in bytes.
func MemTotal() (uint64, error) {
	f, err := os.Open(meminfoPath)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		rest, ok := strings.CutPrefix(s.Text(), "MemTotal:")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			break
		}
		kib, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return 0, err
		}
		return kib * 1024, nil
	}
	return 0, errors.New("no MemTotal in " + meminfoPath)
}

// sliceUnitVersion is the version of the marker and the unit content. A newer
// binary may replace an older marked unit; an older binary leaves a newer
// marker alone.
const sliceUnitVersion = 1

const sliceMarkerPrefix = "# agent-net slice unit v"

func sliceUnitBody(ramBytes uint64) string {
	mib := ramBytes >> 20
	return fmt.Sprintf(`[Unit]
Description=agent-net workers: the heavy work runs below the gateway

[Slice]
CPUWeight=1
IOWeight=1
MemoryMax=%dM
MemorySwapMax=0
`, mib*memoryMaxPercent/100)
}

// legacySliceUnit is the unit that decision 0242 shipped before decision 0243
// added the swap limit and the marker.
func legacySliceUnit(ramBytes uint64) string {
	mib := ramBytes >> 20
	return fmt.Sprintf(`[Unit]
Description=agent-net workers: the heavy work runs below the gateway

[Slice]
CPUWeight=1
IOWeight=1
MemoryHigh=%dM
MemoryMax=%dM
`, mib*50/100, mib*memoryMaxPercent/100)
}

// SliceUnit is the user unit of Slice for a machine with this much physical
// memory. The limits are absolute and computed here: they do not depend on a
// systemd that reads percentages, and the owner sees the numbers. The first
// line marks the file as agent-net's and checksums the rest, so setup and the
// daemon can refresh an unedited unit of an older version without touching one
// the owner changed.
func SliceUnit(ramBytes uint64) string {
	body := sliceUnitBody(ramBytes)
	sum := sha256.Sum256([]byte(body))
	return fmt.Sprintf("%s%d sha256=%x\n%s", sliceMarkerPrefix, sliceUnitVersion, sum, body)
}

// IsAgentNetSliceUnit reports whether raw is a slice unit that agent-net wrote
// and the owner did not edit. It accepts the marked format when the marker
// version is no newer than this binary and the content matches the checksum,
// and the unmarked format of decision 0242 as first shipped for a machine with
// ramBytes, so a machine that already has the old file gets the current one.
// Anything else, including an edited file that still has the marker, belongs
// to the owner and stays.
func IsAgentNetSliceUnit(raw []byte, ramBytes uint64) bool {
	text := string(raw)
	if text == legacySliceUnit(ramBytes) {
		return true
	}
	head, body, ok := strings.Cut(text, "\n")
	if !ok || !strings.HasPrefix(head, sliceMarkerPrefix) {
		return false
	}
	versionText, digest, ok := strings.Cut(strings.TrimPrefix(head, sliceMarkerPrefix), " sha256=")
	if !ok {
		return false
	}
	version, err := strconv.Atoi(versionText)
	if err != nil || version < 1 || version > sliceUnitVersion {
		return false
	}
	sum := sha256.Sum256([]byte(body))
	return digest == fmt.Sprintf("%x", sum)
}
