package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/gateway"
	"github.com/niparis/agent-net/internal/protocol"
)

// A large OpenCode session loads before /api/location answers. The start wait
// must last beyond StartTimeout while the process is alive.
func TestOpenCodeWorkerStartWaitsForSlowLocation(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.StartTimeout = scaled(time.Second)
	w := startWorkerNodeWithDeadline(t, g, set, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	t.Setenv("FAKE_OC_LOCATION_DELAY", scaled(2*time.Second).String())

	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "say ok", Isolation: protocol.IsolationNone})
	if res.Status != "started" {
		t.Fatalf("slow location start result: %+v", res)
	}
}

// Continuing an ended OpenCode worker uses the same wait. The old start
// timeout expired while the resumed session was loading.
func TestOpenCodeWorkerContinueWaitsForSlowLocation(t *testing.T) {
	g := startGatewayWith(t, t.TempDir(), "", 0, func(o *gateway.Options) { o.ResumeAnswerWait = scaled(5 * time.Second) })
	set := shortSet
	set.StartTimeout = scaled(time.Second)
	w := startWorkerNode(t, g, set, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	owner := w.ownerID()

	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1",
		Task: "FAKE:handback first", Isolation: protocol.IsolationNone})
	first := readFake(t, repo)
	w.waitNotice(t, 1)
	eventually(t, "the worker ended and can be continued", func() bool {
		rows, _ := w.d.st.workers()
		return w.d.workerCount() == 0 && len(rows) == 1 && rows[0].Resumable && rows[0].Reported
	})
	t.Setenv("FAKE_OC_LOCATION_DELAY", scaled(2*time.Second).String())

	raw, err := w.cli.call("owner_send", protocol.OwnerSendRequest{To: res.SessionID, Body: "one more thing"})
	if err != nil {
		t.Fatalf("owner_send: %v\ndaemon log:\n%s", err, strings.Join(w.logs.lines(), "\n"))
	}
	var sent protocol.MessageSent
	mustJSON(t, raw, &sent)
	if r := w.replyTo(t, owner, sent.Message.ID); !strings.HasPrefix(r.Body, "ok from worker") {
		t.Fatalf("continued worker reply: %+v", r)
	}
	var rec fakeOCRecord
	eventually(t, "a new OpenCode process continues the session", func() bool {
		raw, err := os.ReadFile(filepath.Join(repo, "fake-opencode.json"))
		rec = fakeOCRecord{}
		return err == nil && json.Unmarshal(raw, &rec) == nil && rec.Pid != 0 && rec.Pid != first.Pid
	})
}

// A worker process that exits while loading the project must fail at once,
// with an error that says it exited.
func TestOpenCodeWorkerExitsFailsFastWhileLoading(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.StartTimeout = scaled(8 * time.Second)
	w := startWorkerNodeWithDeadline(t, g, set, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	t.Setenv("FAKE_OC_LOCATION_EXIT", "1")

	began := time.Now()
	_, err := w.start(protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1", Task: "x"})
	if err == nil || !strings.Contains(err.Error(), "exited") {
		t.Fatalf("start error %v, want an error that names the exit", err)
	}
	if took := time.Since(began); took > scaled(5*time.Second) {
		t.Fatalf("start took %s after the worker exited", took)
	}
	if w.d.workerCount() != 0 {
		t.Errorf("%d workers left after the failed start", w.d.workerCount())
	}
}
