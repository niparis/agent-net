//go:build linux

package daemon

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/lowprio"
	"github.com/niparis/agent-net/internal/protocol"
)

// idleIOClass is the ioprio value of the idle class: (3 << 13) | 0. bfq reads
// it without any cgroup delegation.
const idleIOClass = 3 << 13

func ioClassOf(t *testing.T, pid int) int {
	t.Helper()
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/ioprio")
	if err != nil {
		t.Fatalf("read I/O priority of process %d: %v", pid, err)
	}
	value, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("I/O priority of process %d: %v", pid, err)
	}
	return value
}

// A worker start puts the worker process and the children it already started
// in the idle I/O class, which needs no cgroup delegation.
func TestWorkerProcessGetsTheIdleIOClass(t *testing.T) {
	lowprio.SkipIfDenied(t)
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1", Task: "wait"})
	rec := readFake(t, repo)
	if rec.ChildPid <= 1 {
		t.Fatalf("the fake harness started no child: %+v", rec)
	}
	for _, pid := range []int{rec.Pid, rec.ChildPid} {
		if got := ioClassOf(t, pid); got != idleIOClass {
			t.Errorf("process %d has I/O priority %#x, want the idle class %#x", pid, got, idleIOClass)
		}
	}
}

// A Claude worker is started by Claude's background service, not by the
// daemon, so the class must reach the group once the daemon knows the process.
func TestClaudeWorkerProcessGetsTheIdleIOClass(t *testing.T) {
	lowprio.SkipIfDenied(t)
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	repo := newRepo(t, "shop")
	c.register(t, repo)
	c.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "claude", Model: "haiku", Task: "wait"})
	rec := readClaude(t, repo)
	if rec.ChildPid <= 1 {
		t.Fatalf("the fake Claude session started no child: %+v", rec)
	}
	for _, pid := range []int{rec.Pid, rec.ChildPid} {
		if got := ioClassOf(t, pid); got != idleIOClass {
			t.Errorf("process %d has I/O priority %#x, want the idle class %#x", pid, got, idleIOClass)
		}
	}
}
