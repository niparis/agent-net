package daemon

import (
	"strings"
	"sync"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A message wakes a stopped worker from the gateway queue. The worker starts in
// the same OS wrapper as at its first start, and the notice to its owner says
// so.
func TestQueuedResumeKeepsTheOSSandboxAndSaysSo(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	var mu sync.Mutex
	wrapped := map[string]int{}
	set := shortSet
	set.Max = 1
	set.OSSandbox = []string{"shop"}
	w := startWorkerNode(t, g, set, func(c *Config) {
		c.testOSSandboxReady = func() error { return nil }
		c.testOSSandboxWrap = func(id, bin string, args []string) (string, []string) {
			mu.Lock()
			defer mu.Unlock()
			wrapped[id]++
			return bin, args
		}
	})
	repo := newRepo(t, "shop")
	w.register(t, repo)
	owner := w.ownerID()

	first := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "FAKE:handback first", Isolation: protocol.IsolationNone})
	id := readFake(t, repo).Env["AGENT_NET_WORKER"]
	eventually(t, "the worker ends after its hand-back", func() bool { return w.d.workerCount() == 0 })

	// The only slot is taken, so the wake waits in the gateway queue.
	blocker := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "FAKE:wait-handback", Isolation: protocol.IsolationNone})
	w.cli.mustCall("owner_send", protocol.OwnerSendRequest{To: first.SessionID, Body: "one more thing"})
	w.cli.mustCall("worker_stop", protocol.WorkerStopRequest{Session: blocker.SessionID})

	var notice string
	eventually(t, "the notice of the queued resume", func() bool {
		for _, m := range w.messagesOf(t, owner) {
			if m.From == first.SessionID && strings.Contains(m.Body, "\nstatus: started\n") {
				notice = m.Body
				return true
			}
		}
		return false
	})
	if want := "(sandboxed by " + osSandboxName + ")"; !strings.Contains(notice, want) {
		t.Errorf("the notice lacks %q:\n%s", want, notice)
	}
	// A restart that finds its worker already running reports the wrapper too.
	res, err := w.d.resumeWorkerSession(t.Context(), first.SessionID, owner, true)
	if err != nil || res.OSSandbox != osSandboxName {
		t.Errorf("resume of the running worker: %+v, %v", res, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if wrapped[id] != 2 {
		t.Errorf("the worker was wrapped %d times, want 2 (start and resume)", wrapped[id])
	}
}
