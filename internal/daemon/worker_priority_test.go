package daemon

import (
	"testing"

	"github.com/niparis/agent-net/internal/lowprio"
	"github.com/niparis/agent-net/internal/protocol"
)

func wantLowestPriority(t *testing.T, pid int) {
	t.Helper()
	if nice, err := lowprio.NiceOf(pid); err != nil || nice != lowprio.Nice {
		t.Errorf("process %d has nice %d (%v), want %d", pid, nice, err, lowprio.Nice)
	}
}

// A worker the daemon starts itself runs below the gateway and the daemon.
func TestWorkerProcessRunsAtLowestPriority(t *testing.T) {
	lowprio.SkipIfDenied(t)
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1", Task: "wait"})
	wantLowestPriority(t, readFake(t, repo).Pid)
}

// A Claude worker is started by Claude's background service, not by the
// daemon, so it is lowered once the daemon knows its process.
func TestClaudeWorkerProcessRunsAtLowestPriority(t *testing.T) {
	lowprio.SkipIfDenied(t)
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	repo := newRepo(t, "shop")
	c.register(t, repo)
	c.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "claude", Model: "haiku", Task: "wait"})
	wantLowestPriority(t, readClaude(t, repo).Pid)
}
