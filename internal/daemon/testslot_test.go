package daemon

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/gateway"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/usage"
)

func acquireTestSlot(t *testing.T, lc *localClient, cwd string) protocol.TestSlotResult {
	t.Helper()
	return acquireTestSlotReq(t, lc, protocol.TestSlotRequest{Cwd: cwd})
}

func acquireTestSlotReq(t *testing.T, lc *localClient, req protocol.TestSlotRequest) protocol.TestSlotResult {
	t.Helper()
	var r protocol.TestSlotResult
	if err := json.Unmarshal(lc.mustCall(protocol.OpTestSlot, req), &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func testSlotHeld(d *Daemon) bool {
	d.tmu.Lock()
	defer d.tmu.Unlock()
	return d.testSlot != nil
}

// One suite at a time per machine: the second asks, is told its place, and
// gets the slot after the first lets go.
func TestTestSlotOnePerMachineAndQueue(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, queueSet, withLoad(&fakeLoad{l: roomyLoad()}))
	a := cliClient(t, w.node)
	b := cliClient(t, w.node)

	first := acquireTestSlot(t, a, "")
	if !first.Admitted || first.Parallel != 5 {
		t.Fatalf("first suite: %+v, want admitted with 5 parallel", first)
	}
	if first.TimeoutSeconds != int64((90 * time.Minute).Seconds()) {
		t.Fatalf("timeout %d s, want the merger.test_timeout default of 90m", first.TimeoutSeconds)
	}
	second := acquireTestSlot(t, b, "")
	if second.Admitted || second.Position != 1 {
		t.Fatalf("second suite: %+v, want queued at position 1", second)
	}
	again := acquireTestSlot(t, b, "")
	if again.Admitted || again.Position != 1 {
		t.Fatalf("second suite asked again: %+v, want the same place", again)
	}
	a.c.Close()
	eventually(t, "the test slot frees when its client disconnects", func() bool { return !testSlotHeld(w.d) })
	third := acquireTestSlot(t, b, "")
	if !third.Admitted || third.Parallel != 5 {
		t.Fatalf("queued suite after the holder left: %+v", third)
	}
}

// The parallelism is the free cores under workers.cpu_target, at least one,
// with no fixed cap.
func TestTestSlotParallelFollowsFreeCores(t *testing.T) {
	cases := []struct {
		name    string
		load    MachineLoad
		target  float64
		pending float64
		own     float64
		want    int
	}{
		{"roomy eight cores", roomyLoad(), 75, 0, 0, 5},
		{"sixteen idle cores", MachineLoad{Cores: 16, CPU5: 0}, 75, 0, 0, 12},
		{"two idle cores", MachineLoad{Cores: 2, CPU5: 0}, 75, 0, 0, 1},
		{"near the target", MachineLoad{Cores: 8, CPU5: 74}, 75, 0, 0, 1},
		{"pending workers", roomyLoad(), 75, 5, 0, 1},
		{"unknown core count", MachineLoad{}, 75, 0, 0, 1},
		{"higher target", roomyLoad(), 100, 0, 0, 7},
	}
	for _, c := range cases {
		if got := testParallel(c.load, c.target, c.pending, c.own); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

// A suite is sized from the machine's 5-minute average, but the caller's own
// tree is credited back: the previous suite it ran stays in that average for
// minutes. The same load from another tree counts in full.
func TestTestSlotParallelCreditsTheCallersOwnTree(t *testing.T) {
	// 16 cores at target 75: a 12-core budget. The average shows 90% busy
	// (14.4 cores), 12.8 of them the caller's own work.
	own := MachineLoad{Cores: 16, CPU5: 90}
	if got := testParallel(own, 75, 0, 12.8); got != 10 {
		t.Fatalf("own load credited: %d, want 10 of the 12-core budget", got)
	}
	if got := testParallel(own, 75, 0, 0); got >= 10 {
		t.Fatalf("same load from another tree: %d, want fewer than 10", got)
	}
}

// treeReader feeds fixed snapshots to a usage sampler.
type treeReader struct {
	snaps []usage.Snapshot
	i     int
}

func (r *treeReader) Read(context.Context) (usage.Snapshot, error) {
	s := r.snaps[len(r.snaps)-1]
	if r.i < len(r.snaps) {
		s = r.snaps[r.i]
		r.i++
	}
	return s, nil
}

func (r *treeReader) Args(context.Context, []int) map[int]string { return nil }

// The caller's own session tree is credited; a worker the caller started is
// not, because that worker is still running and still uses its CPU. A caller
// that maps to no session credits nothing.
func TestCallerTreeCoresCreditsTheCallersTrees(t *testing.T) {
	self := os.Getpid()
	workerPID := self + 1
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	snap := func(sec int, selfCPU, workerCPU float64) usage.Snapshot {
		return usage.Snapshot{At: at.Add(time.Duration(sec) * time.Second),
			Procs: map[int]usage.Proc{
				self:      {PID: self, PPID: 1, Start: 1, CPU: selfCPU},
				workerPID: {PID: workerPID, PPID: 1, Start: 2, CPU: workerCPU},
			},
			M: usage.Machine{Cores: 16, MemUsed: 1 << 30, MemTotal: 16 << 30}}
	}
	r := &treeReader{snaps: []usage.Snapshot{snap(0, 0, 0), snap(10, 10, 5)}}
	s := usage.NewWith(r, time.Hour, 5*time.Minute, func() []int { return []int{self, workerPID} })
	ctx := context.Background()
	s.Sample(ctx)
	s.Sample(ctx)
	d := &Daemon{cfg: Config{UsageSampler: s},
		sessions: map[string]*localSession{"claude/x": {sessionID: "s_own", info: protocol.SessionInfo{PID: self}}},
		workers:  map[string]*worker{"w_x": {id: "w_x", pid: workerPID, owner: "s_own", sessionID: "s_worker"}}}
	lc := &localConn{d: d, peerPID: self}
	// The session's tree ran at 100% of a core. Its worker ran at 50%, which
	// is not credited.
	if got := d.callerTreeCores(lc); math.Abs(got-1) > 1e-9 {
		t.Fatalf("own tree: %v cores, want 1", got)
	}
	if got := (&Daemon{cfg: d.cfg}).callerTreeCores(lc); got != 0 {
		t.Fatalf("a caller with no session: %v cores, want 0", got)
	}
}

// A slot whose client connection died is free again, and the daemon frees it.
func TestTestSlotFreedWhenClientDisconnects(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, queueSet, withLoad(&fakeLoad{l: roomyLoad()}))
	a := cliClient(t, w.node)
	if r := acquireTestSlot(t, a, ""); !r.Admitted {
		t.Fatalf("first suite: %+v", r)
	}
	if !testSlotHeld(w.d) {
		t.Fatal("the daemon does not hold the slot")
	}
	a.c.Close()
	eventually(t, "the dead client's slot is released", func() bool { return !testSlotHeld(w.d) })
}

// A running suite is load for workers: it counts against the machine cap and
// takes its place in the load figures. A request with no class is a gate slot,
// so an older test-run that sends no class still drains workers.
func TestTestSlotCountsForWorkerAdmission(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	set := queueSet
	set.Max = 1
	w := startWorkerNode(t, g, set, withLoad(&fakeLoad{l: roomyLoad()}))
	a := cliClient(t, w.node)
	if r := acquireTestSlot(t, a, ""); !r.Admitted || r.Class != protocol.SlotClassGate {
		t.Fatalf("acquire with no class: %+v, want admitted as gate", r)
	}
	w.d.qmu.Lock()
	dec := w.d.admission("opencode", "fake/m1")
	w.d.qmu.Unlock()
	if dec.OK || dec.Room != protocol.RoomGate {
		t.Fatalf("a worker beside a slot with no class: %+v, want the gate room", dec)
	}
	a.c.Close()
	eventually(t, "the gate slot is released", func() bool { return !testSlotHeld(w.d) })

	b := cliClient(t, w.node)
	if r := acquireTestSlotReq(t, b, protocol.TestSlotRequest{Class: protocol.SlotClassHeavy}); !r.Admitted || r.Class != protocol.SlotClassHeavy {
		t.Fatalf("heavy acquire: %+v", r)
	}
	w.d.qmu.Lock()
	dec = w.d.admission("opencode", "fake/m1")
	w.d.qmu.Unlock()
	if dec.OK || dec.Room != protocol.RoomCap {
		t.Fatalf("a worker beside a heavy suite: %+v, want the machine cap", dec)
	}
}

// The timeout setting is readable with the repo context and falls back to the
// network value.
func TestTestSlotTimeoutFromSettings(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, queueSet, withLoad(&fakeLoad{l: roomyLoad()}))
	if got := w.d.testTimeout(""); got != 90*time.Minute {
		t.Fatalf("timeout %s, want 90m", got)
	}
}

// A gate slot drains workers while held or waiting, reporting RoomGate and
// Draining=true, and returns to RoomOK when released.
func TestSlotGateDrainsWorkersAndReportsRoomGate(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, queueSet, withLoad(&fakeLoad{l: roomyLoad()}))
	a := cliClient(t, w.node)
	r := acquireTestSlotReq(t, a, protocol.TestSlotRequest{Class: protocol.SlotClassGate})
	if !r.Admitted || r.Class != protocol.SlotClassGate {
		t.Fatalf("gate acquire: %+v", r)
	}
	w.d.qmu.Lock()
	dec := w.d.admission("opencode", "fake/m1")
	w.d.qmu.Unlock()
	if dec.OK || dec.Room != protocol.RoomGate {
		t.Fatalf("worker admission while gate held: %+v, want RoomGate", dec)
	}
	u := w.d.testSlotUsage()
	if !u.Draining || u.Class != protocol.SlotClassGate {
		t.Fatalf("usage while gate held: %+v, want Draining=true Class=gate", u)
	}
	a.c.Close()
	eventually(t, "gate slot released and draining cleared", func() bool {
		w.d.qmu.Lock()
		dec := w.d.admission("opencode", "fake/m1")
		w.d.qmu.Unlock()
		return dec.OK && dec.Room == protocol.RoomOK && !w.d.testSlotUsage().Draining
	})
}

// A waiting gate slot blocks new workers with RoomGate even while a heavy slot
// currently holds the slot.
func TestSlotGateDrainingWhileWaiting(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	set := queueSet
	set.Max = 4
	w := startWorkerNode(t, g, set, withLoad(&fakeLoad{l: roomyLoad()}))
	heavy := cliClient(t, w.node)
	if r := acquireTestSlotReq(t, heavy, protocol.TestSlotRequest{Class: protocol.SlotClassHeavy}); !r.Admitted {
		t.Fatalf("heavy acquire: %+v", r)
	}
	// Heavy alone does not drain workers.
	w.d.qmu.Lock()
	dec := w.d.admission("opencode", "fake/m1")
	w.d.qmu.Unlock()
	if !dec.OK || dec.Room != protocol.RoomOK {
		t.Fatalf("worker admission beside heavy: %+v, want RoomOK", dec)
	}
	// Once a gate waiter enters the queue, workers are drained with RoomGate.
	gate := cliClient(t, w.node)
	if r := acquireTestSlotReq(t, gate, protocol.TestSlotRequest{Class: protocol.SlotClassGate}); r.Admitted || r.Position != 1 {
		t.Fatalf("gate wait: %+v, want queued at position 1", r)
	}
	w.d.qmu.Lock()
	dec = w.d.admission("opencode", "fake/m1")
	w.d.qmu.Unlock()
	if dec.OK || dec.Room != protocol.RoomGate {
		t.Fatalf("worker admission while gate waiting: %+v, want RoomGate", dec)
	}
	if u := w.d.testSlotUsage(); !u.Draining || len(u.Queued) != 1 || u.Queued[0].Class != protocol.SlotClassGate {
		t.Fatalf("usage while gate waiting: %+v", u)
	}
}

// Gate waiters jump ahead of heavy waiters in the slot queue.
func TestSlotGateJumpsAheadOfHeavyWaiters(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, queueSet, withLoad(&fakeLoad{l: roomyLoad()}))
	holder := cliClient(t, w.node)
	if r := acquireTestSlotReq(t, holder, protocol.TestSlotRequest{Class: protocol.SlotClassHeavy}); !r.Admitted {
		t.Fatalf("holder acquire: %+v", r)
	}
	heavyWaiter := cliClient(t, w.node)
	if r := acquireTestSlotReq(t, heavyWaiter, protocol.TestSlotRequest{Class: protocol.SlotClassHeavy}); r.Admitted || r.Position != 1 {
		t.Fatalf("heavy waiter: %+v, want position 1", r)
	}
	gateWaiter := cliClient(t, w.node)
	if r := acquireTestSlotReq(t, gateWaiter, protocol.TestSlotRequest{Class: protocol.SlotClassGate}); r.Admitted || r.Position != 1 {
		t.Fatalf("gate waiter: %+v, want position 1 ahead of heavy", r)
	}
	// Heavy waiter is now pushed to position 2.
	if r := acquireTestSlotReq(t, heavyWaiter, protocol.TestSlotRequest{Class: protocol.SlotClassHeavy}); r.Admitted || r.Position != 2 {
		t.Fatalf("heavy waiter after gate: %+v, want position 2", r)
	}
	holder.c.Close()
	eventually(t, "heavy holder released", func() bool { return !testSlotHeld(w.d) })

	// Heavy waiter still cannot take the slot while gate is ahead.
	if r := acquireTestSlotReq(t, heavyWaiter, protocol.TestSlotRequest{Class: protocol.SlotClassHeavy}); r.Admitted || r.Position != 2 {
		t.Fatalf("heavy waiter before gate: %+v, want position 2", r)
	}
	// Gate waiter takes the slot next.
	if r := acquireTestSlotReq(t, gateWaiter, protocol.TestSlotRequest{Class: protocol.SlotClassGate}); !r.Admitted {
		t.Fatalf("gate waiter acquire: %+v", r)
	}
	gateWaiter.c.Close()
	eventually(t, "gate slot released", func() bool { return !testSlotHeld(w.d) })

	// Now heavy waiter is admitted.
	if r := acquireTestSlotReq(t, heavyWaiter, protocol.TestSlotRequest{Class: protocol.SlotClassHeavy}); !r.Admitted {
		t.Fatalf("heavy waiter after gate: %+v", r)
	}
}

// Requires validates against machines.tags for the local node and rejects
// immediately when a required tag is missing.
func TestSlotRequiresMachineTags(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, queueSet, withLoad(&fakeLoad{l: roomyLoad()}))
	if _, err := g.gw.Store().WriteSettings([]gateway.SettingsChange{
		{Key: "machines.tags", Level: "machine", Scope: w.node.cfg.NodeID, Value: json.RawMessage(`["gpu","linux"]`)},
	}, "owner", "fixture"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "machine tags reach daemon snapshot", func() bool {
		return missingSlotTag(w.d.SettingsSnapshot(), w.node.cfg.NodeID, []string{"gpu", "linux"}) == ""
	})
	c := cliClient(t, w.node)
	if r := acquireTestSlotReq(t, c, protocol.TestSlotRequest{Class: protocol.SlotClassHeavy, Requires: []string{"gpu", "tpu"}}); r.Admitted || !r.Rejected {
		t.Fatalf("missing tag: %+v, want Rejected=true Admitted=false", r)
	}
	if r := acquireTestSlotReq(t, c, protocol.TestSlotRequest{Class: protocol.SlotClassHeavy, Requires: []string{"gpu", "linux"}}); !r.Admitted || r.Rejected {
		t.Fatalf("matching tags: %+v, want Admitted=true", r)
	}
	c.c.Close()
	eventually(t, "the slot is released", func() bool { return !testSlotHeld(w.d) })

	// Tags match regardless of case and surrounding spaces.
	d := cliClient(t, w.node)
	if r := acquireTestSlotReq(t, d, protocol.TestSlotRequest{Class: protocol.SlotClassHeavy, Requires: []string{"GPU", "TPU"}}); r.Admitted || !r.Rejected {
		t.Fatalf("missing tag in other case: %+v, want Rejected=true", r)
	}
	if r := acquireTestSlotReq(t, d, protocol.TestSlotRequest{Class: protocol.SlotClassHeavy, Requires: []string{"GPU", " Linux "}}); !r.Admitted || r.Rejected {
		t.Fatalf("matching tags in other case: %+v, want Admitted=true", r)
	}
}

// A daemon restart drops the connection that held the slot, but the suite runs
// on. It asks again with Resume: the new daemon holds the slot for it, so the
// next suite waits, and a suite that is already running is never queued.
func TestTestSlotResumeGivesTheSlotBackToARunningSuite(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, queueSet, withLoad(&fakeLoad{l: roomyLoad()}))
	running := cliClient(t, w.node)
	next := cliClient(t, w.node)

	got := acquireTestSlotReq(t, running, protocol.TestSlotRequest{Class: protocol.SlotClassGate, Resume: true, Parallel: 3})
	if !got.Admitted || got.Parallel != 3 || got.Class != protocol.SlotClassGate {
		t.Fatalf("resume: %+v, want admitted with its 3 cores", got)
	}
	if held := w.d.runningTestSlot(); held == nil || held.parallel != 3 {
		t.Fatalf("slot after resume: %+v", held)
	}
	if queued := acquireTestSlot(t, next, ""); queued.Admitted || queued.Position != 1 {
		t.Fatalf("the next suite: %+v, want queued behind the resumed one", queued)
	}
	again := acquireTestSlotReq(t, running, protocol.TestSlotRequest{Resume: true, Parallel: 3})
	if !again.Admitted || again.Parallel != 3 {
		t.Fatalf("a second resume on the same connection: %+v", again)
	}
	running.c.Close()
	eventually(t, "the resumed slot frees when its suite's connection closes", func() bool { return !testSlotHeld(w.d) })
}

// When another suite was admitted first, the resumed suite is told it has no
// slot. It is not queued and the holder keeps the slot.
func TestTestSlotResumeDoesNotTakeAHeldSlot(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, queueSet, withLoad(&fakeLoad{l: roomyLoad()}))
	holder := cliClient(t, w.node)
	running := cliClient(t, w.node)
	if r := acquireTestSlot(t, holder, ""); !r.Admitted {
		t.Fatalf("holder: %+v", r)
	}
	got := acquireTestSlotReq(t, running, protocol.TestSlotRequest{Resume: true, Parallel: 2})
	if got.Admitted || got.Rejected || got.Position != 0 {
		t.Fatalf("resume against a held slot: %+v, want a plain no", got)
	}
	if u := w.d.testSlotUsage(); !u.Held || len(u.Queued) != 0 {
		t.Fatalf("slot usage after the refused resume: %+v, want held and no queue", u)
	}
}
