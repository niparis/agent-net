package daemon

import (
	"context"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestQueuedWorkerTaskArrivesOnRunningWorker(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	ownerNode := startWorkerNode(t, g, shortSet, nil)
	starter := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "running")
	starter.register(t, repo)
	_, ownerID := helloPi(t, ownerNode.node, "caller", repo, true)
	ref := protocol.NewID("q")
	if err := g.gw.Store().TrackWorkerStart(ref, starter.cfg.NodeID, ownerID, "running", "opencode", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := starter.d.startWorker(context.Background(), protocol.WorkerLaunch{StartRef: ref, Owner: ownerID, Project: "running", Path: repo, Harness: "opencode", Model: "fake/m1", Task: "running task canary"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "running worker receives task", func() bool {
		for _, m := range ownerNode.messagesOf(t, ownerID) {
			if m.From == ownerID && m.Type == protocol.TypeRequest && strings.Contains(m.Body, "running task canary") {
				return protocol.IsWorkerTask(m) && m.WorkerTask != nil && starter.d.workerBySession(m.To) != nil
			}
		}
		return false
	})
	// A stop before the task send returns cuts it, and the send then waits
	// queuedStartWait for the link, since nothing cancels this test's context.
	finishStarts(t, starter.d)
}
