package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

type foundStart struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Project  string `json:"project"`
	State    string `json:"state"`
	Position int    `json:"position"`
	Reason   string `json:"reason"`
}

// findRows is agent_workers_find as the session pi sees it, by row id.
func findRows(t *testing.T, pi *localClient, state string) map[string]foundStart {
	t.Helper()
	var out struct {
		Items []foundStart `json:"items"`
	}
	args := map[string]any{}
	if state != "" {
		args["state"] = state
	}
	raw := pi.mustCall(protocol.MethodWorkersFind, args)
	// go test -v shows what the caller sees at each step.
	t.Logf("agent_workers_find %v: %s", args, raw)
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	rows := map[string]foundStart{}
	for _, row := range out.Items {
		rows[row.ID] = row
	}
	return rows
}

// taskGates makes the judge of a start wait until the gate of its task opens,
// so a test decides when each accepted start goes on.
type taskGates struct {
	mu    sync.Mutex
	gates map[string]chan struct{}
}

func (g *taskGates) gate(task string) chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.gates == nil {
		g.gates = map[string]chan struct{}{}
	}
	if g.gates[task] == nil {
		g.gates[task] = make(chan struct{})
	}
	return g.gates[task]
}

func (g *taskGates) open(task string) { close(g.gate(task)) }

func (g *taskGates) config(c *Config) {
	c.testStartBudget = 100 * time.Millisecond
	c.testAssess = func(ctx context.Context, _, task string) *protocol.WorkerAssessment {
		for _, name := range []string{"first", "second"} {
			if strings.Contains(task, name) {
				select {
				case <-g.gate(name):
				case <-ctx.Done():
				}
			}
		}
		return &protocol.WorkerAssessment{RunID: protocol.NewID("k"), Label: "normal", PickerLabel: "normal", AssessedAt: time.Now().Unix()}
	}
}

// startFindNode is a worker node with a registered project "shop" and an agent
// session that starts workers there.
func startFindNode(t *testing.T, cfg ...func(*Config)) (w *workerNode, pi *localClient, owner, repo string) {
	t.Helper()
	g := startGateway(t, t.TempDir(), "")
	w = startWorkerNode(t, g, queueSet, func(c *Config) {
		for _, f := range cfg {
			f(c)
		}
	})
	repo = newRepo(t, "shop")
	w.register(t, repo)
	pi, owner = helloPi(t, w.node, "caller", "/work/caller", true)
	return w, pi, owner, repo
}

// acceptedStartFor starts a worker whose judge waits, and returns the start id.
func acceptedStartFor(t *testing.T, pi *localClient, task, title string) string {
	t.Helper()
	res := startFrom(t, pi, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: task, Title: title})
	if res.Status != "accepted" || res.StartID == "" {
		t.Fatalf("start: %+v", res)
	}
	return res.StartID
}

func awaitStartSettled(t *testing.T, w *workerNode, id string) {
	t.Helper()
	eventually(t, "start "+id+" ends", func() bool {
		w.d.acceptedMu.Lock()
		defer w.d.acceptedMu.Unlock()
		e := w.d.accepted[id]
		return e != nil && e.Settled
	})
}

func TestWorkersFindShowsAStartBeingJudgedAndStopCancelsIt(t *testing.T) {
	t.Parallel()
	var gates taskGates
	var launches atomic.Int32
	w, pi, _, _ := startFindNode(t, gates.config, gatewayHook("worker.start", func(context.Context, int32) (json.RawMessage, bool, error) {
		return nil, false, nil
	}, &launches))
	id := acceptedStartFor(t, pi, "first", "fix the till")

	row := findRows(t, pi, "")[id]
	if row.State != "judging" || row.Title != "fix the till" || row.Project != "shop" {
		t.Fatalf("a start being judged: %+v", row)
	}
	if _, err := pi.call("worker_stop", protocol.WorkerStopRequest{Session: id}); err != nil {
		t.Fatalf("stop a start being judged: %v", err)
	}
	awaitStartSettled(t, w, id)
	if n := launches.Load(); n != 0 {
		t.Errorf("the gateway was asked to launch the cancelled start %d times", n)
	}
	if rows := findRows(t, pi, "any"); len(rows) != 0 {
		t.Errorf("a cancelled start is still listed: %+v", rows)
	}
}

// awaitNoWorkerProcess waits until the machine runs no worker. Its own table
// has a worker from the launch on, before any list shows it.
func awaitNoWorkerProcess(t *testing.T, w *workerNode) {
	t.Helper()
	eventually(t, "the machine ends the cancelled worker", func() bool {
		w.d.wmu.Lock()
		defer w.d.wmu.Unlock()
		return len(w.d.workers) == 0
	})
}

// The launch is already asked for, so the stop takes back what it makes: the
// worker ends and never gets its task.
func TestStopOfALaunchingStartEndsItsWorker(t *testing.T) {
	t.Parallel()
	var tasks atomic.Int32
	asked, release := make(chan struct{}), make(chan struct{})
	w, pi, _, _ := startFindNode(t, func(c *Config) {
		c.testStartBudget = 100 * time.Millisecond
		c.testGatewayCall = func(ctx context.Context, typ string, params any) (json.RawMessage, bool, error) {
			switch p := params.(type) {
			case protocol.WorkerStartFrame:
				if typ == "worker.start" {
					close(asked)
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
			case protocol.MsgSend:
				if p.WorkerTask {
					tasks.Add(1)
				}
			}
			return nil, false, nil
		}
	})
	res := startFrom(t, pi, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x", Isolation: protocol.IsolationWorktree})
	if res.Status != "accepted" {
		t.Fatalf("start: %+v", res)
	}
	id := res.StartID
	<-asked
	if _, err := pi.call("worker_stop", protocol.WorkerStopRequest{Session: id}); err != nil {
		t.Fatalf("stop a start being launched: %v", err)
	}
	close(release)
	awaitStartSettled(t, w, id)
	awaitNoWorkerProcess(t, w)
	if n := tasks.Load(); n != 0 {
		t.Errorf("the cancelled worker was sent its task %d times", n)
	}
}

// A worktree start is answered while its checkout still runs. Until the worker
// runs, the start stays listed and can still be cancelled.
func TestStopOfAStartInCheckoutKeepsItsTaskBack(t *testing.T) {
	t.Parallel()
	var tasks atomic.Int32
	var gates taskGates
	w, pi, _, repo := startFindNode(t, gates.config, func(c *Config) {
		c.testGatewayCall = func(_ context.Context, _ string, params any) (json.RawMessage, bool, error) {
			if p, ok := params.(protocol.MsgSend); ok && p.WorkerTask {
				tasks.Add(1)
			}
			return nil, false, nil
		}
	})
	release := holdCheckout(t, repo)
	res := startFrom(t, pi, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "first", Title: "fix the till", Isolation: protocol.IsolationWorktree})
	if res.Status != "accepted" {
		t.Fatalf("start: %+v", res)
	}
	gates.open("first")
	awaitStartSettled(t, w, res.StartID)

	if row := findRows(t, pi, "")[res.StartID]; row.State != "starting" || row.Title != "fix the till" {
		t.Fatalf("a start in checkout: %+v", row)
	}
	if _, err := pi.call("worker_stop", protocol.WorkerStopRequest{Session: res.StartID}); err != nil {
		t.Fatalf("stop a start in checkout: %v", err)
	}
	if rows := findRows(t, pi, ""); len(rows) != 0 {
		t.Errorf("a cancelled start is still listed: %+v", rows)
	}
	release()
	awaitNoWorkerProcess(t, w)
	if n := tasks.Load(); n != 0 {
		t.Errorf("the cancelled worker was sent its task %d times", n)
	}
}

// holdCheckout makes every worktree checkout of repo wait until release.
func holdCheckout(t *testing.T, repo string) (release func()) {
	t.Helper()
	open := filepath.Join(t.TempDir(), "go")
	hook := "#!/bin/sh\nwhile [ ! -e '" + open + "' ]; do sleep 0.05; done\n"
	if err := os.WriteFile(filepath.Join(repo, ".git", "hooks", "post-checkout"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	release = func() {
		if err := os.WriteFile(open, nil, 0o644); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(release)
	return release
}

func TestWorkersFindShowsQueuedStartsWithTheirPosition(t *testing.T) {
	t.Parallel()
	var gates taskGates
	fl := &fakeLoad{l: cpuBusy()}
	w, pi, _, _ := startFindNode(t, gates.config, withLoad(fl))
	first := acceptedStartFor(t, pi, "first", "first fix")
	second := acceptedStartFor(t, pi, "second", "second fix")
	gates.open("first")
	awaitStartTarget(w, t, first, protocol.QueueIDPrefix)
	gates.open("second")
	awaitStartTarget(w, t, second, protocol.QueueIDPrefix)

	rows := findRows(t, pi, "")
	if len(rows) != 2 {
		t.Fatalf("rows: %+v", rows)
	}
	for id, want := range map[string]foundStart{first: {Title: "first fix", Position: 1}, second: {Title: "second fix", Position: 2}} {
		if got := rows[id]; got.State != "queued" || got.Position != want.Position || got.Title != want.Title {
			t.Errorf("queued start %s: %+v, want position %d", id, got, want.Position)
		}
	}
}

func TestWorkersFindShowsAStartThatFailedWithItsReason(t *testing.T) {
	t.Parallel()
	var gates taskGates
	var launches atomic.Int32
	w, pi, _, _ := startFindNode(t, gates.config, gatewayHook("worker.start", func(context.Context, int32) (json.RawMessage, bool, error) {
		return nil, true, RemoteError("machine nas refused the worker: the disk is full")
	}, &launches))
	id := acceptedStartFor(t, pi, "first", "fix the till")
	gates.open("first")
	awaitStartSettled(t, w, id)

	for _, state := range []string{"ended", "any"} {
		row := findRows(t, pi, state)[id]
		if row.State != "failed" || !strings.Contains(row.Reason, "the disk is full") || row.Title != "fix the till" {
			t.Errorf("state %s: a failed start: %+v", state, row)
		}
	}
	if rows := findRows(t, pi, ""); len(rows) != 0 {
		t.Errorf("a failed start is listed as running: %+v", rows)
	}
}

// Only the gateway sees a queued start fail, so it keeps the reason.
func TestWorkersFindShowsAQueuedStartThatFailed(t *testing.T) {
	t.Parallel()
	fl := &fakeLoad{l: cpuBusy()}
	_, pi, _, repo := startFindNode(t, withLoad(fl))
	res := startFrom(t, pi, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x", Title: "fix the till"})
	if res.Status != "queued" {
		t.Fatalf("start: %+v", res)
	}
	if err := os.RemoveAll(repo); err != nil {
		t.Fatal(err)
	}
	fl.set(roomyLoad())
	eventually(t, "the queued start shows as failed", func() bool {
		row := findRows(t, pi, "any")[res.QueueID]
		return row.State == "failed" && row.Title == "fix the till" && strings.Contains(row.Reason, "is not there")
	})
}

// Without the gateway's starts the list still shows the workers and the starts
// this machine knows, and says what may be missing.
func TestWorkersFindListsWorkersWhenTheStartsCannotBeRead(t *testing.T) {
	t.Parallel()
	var gates taskGates
	var reads atomic.Int32
	_, pi, _, _ := startFindNode(t, gates.config, gatewayHook("query.starts", func(context.Context, int32) (json.RawMessage, bool, error) {
		return nil, true, errNotConnected
	}, &reads))
	startFrom(t, pi, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"})
	judging := acceptedStartFor(t, pi, "first", "fix the till")

	eventually(t, "the worker and the judging start are listed with a note", func() bool {
		var out struct {
			Items []foundStart `json:"items"`
			Note  string       `json:"note"`
		}
		raw := pi.mustCall(protocol.MethodWorkersFind, map[string]any{})
		t.Logf("agent_workers_find: %s", raw)
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		states := map[string]string{}
		for _, row := range out.Items {
			states[row.State] = row.ID
		}
		return len(out.Items) == 2 && states["running"] != "" && states["judging"] == judging &&
			strings.Contains(out.Note, "could not be read") && strings.Contains(out.Note, "not connected to the gateway")
	})
}
