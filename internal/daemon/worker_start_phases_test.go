package daemon

import (
	"strconv"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// The node's worker.started line splits its share of a start into git_fetch,
// worktree and spawn, so a day of logs shows where start time goes.
func TestWorkerStartedLogHasNodePhases(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	pi, _ := helloPi(t, w.node, "caller", repo, true)
	res := startFrom(t, pi, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "do work", Isolation: protocol.IsolationWorktree})
	var line string
	eventually(t, "the daemon worker.started line", func() bool {
		for _, l := range w.logs.lines("worker.started", "session="+res.SessionID) {
			line = l
			return true
		}
		return false
	})
	for _, key := range []string{"git_fetch_ms", "worktree_ms", "spawn_ms"} {
		if _, ok := nodePhaseMS(line, key); !ok {
			t.Fatalf("the worker.started line has no %s: %s", key, line)
		}
	}
}

// nodePhaseMS returns the value of key in a key=value log line.
func nodePhaseMS(line, key string) (int64, bool) {
	for _, field := range strings.Fields(line) {
		if v, ok := strings.CutPrefix(field, key+"="); ok {
			n, err := strconv.ParseInt(v, 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}
