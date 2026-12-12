package daemon

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestGatewayLaunchDoesNotJoinDaemonQueue(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, queueSet, withLoad(&fakeLoad{l: cpuBusy()}))
	out, launchErr := w.d.startWorker(t.Context(), protocol.WorkerLaunch{Path: t.TempDir(), NoQueue: true, StartRef: "q_wait", Owner: "caller", Project: "shop", Harness: "opencode", Model: "fake/m1"})
	if launchErr != nil || !out.NoRoom || out.Queued || out.Reason == "" {
		t.Fatalf("want no room without a daemon queue entry: %+v %v", out, launchErr)
	}
	n, err := w.d.st.queueLen()
	if err != nil || n != 0 {
		t.Fatalf("daemon queue length: %d %v", n, err)
	}
}
