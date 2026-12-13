package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// The machine's test slot (decision: merger suites obey worker admission).
// A merger runs every local suite through `agent-net test-run`, which asks the
// daemon for this slot. One suite runs at a time per machine, so a second
// waits in a queue and is told its place. A running suite is load like a
// worker: worker admission counts it and its granted cores. The slot lives on
// the client's connection, so a suite that exits, crashes or is killed frees
// it when the connection closes.

const (
	// testTimeoutDefault is the wall-clock limit when merger.test_timeout has
	// no value.
	testTimeoutDefault = 90 * time.Minute
	// testAdmissionRAM is used when the recipe has no default worker RAM.
	testAdmissionRAM = 600 << 20
)

// testSlotState is the suite that holds the machine's slot.
type testSlotState struct {
	conn *localConn
	// The session and folder that asked, kept from the request: the process
	// tree that maps the connection to them is gone once the harness stops.
	sessionID, name, cwd string
	startedAt            time.Time
	parallel             int
	// cost is what worker admission counts while the suite runs.
	cost WorkerCost
}

// runningTestSlot is the suite that holds the slot, or nil. The copy is made
// under the lock so admissions can read it without holding tmu.
func (d *Daemon) runningTestSlot() *testSlotState {
	d.tmu.Lock()
	defer d.tmu.Unlock()
	if d.testSlot == nil {
		return nil
	}
	copy := *d.testSlot
	return &copy
}

// testSlotUsage is the test slot as the machine report shows it: the holder,
// the parallel count, and the sessions queued behind it. A free slot reports
// the count its next suite would get.
func (d *Daemon) testSlotUsage() *protocol.TestSlotUsage {
	d.recordTestRunOwners()
	d.tmu.Lock()
	var holder *testSlotState
	if d.testSlot != nil {
		copy := *d.testSlot
		holder = &copy
	}
	var waiters []testSlotWaiter
	for _, w := range d.testWait {
		waiters = append(waiters, *w)
	}
	d.tmu.Unlock()

	u := &protocol.TestSlotUsage{Held: holder != nil}
	u.Parallel = d.testParallelNow(0)
	if holder != nil {
		u.Parallel = holder.parallel
		u.HeldBy, u.HeldByName = holder.sessionID, holder.name
	}
	for _, w := range waiters {
		u.Queued = append(u.Queued, protocol.TestSlotWaiter{SessionID: w.sessionID, Name: w.name})
	}
	return u
}

// recordTestRunOwners names the runs that asked before their session had a
// gateway ID. Call it while the harnesses live: the process tree is what shows
// whose each run is.
func (d *Daemon) recordTestRunOwners() {
	var unnamed []testSlotWaiter
	d.tmu.Lock()
	if s := d.testSlot; s != nil && s.sessionID == "" {
		unnamed = append(unnamed, testSlotWaiter{conn: s.conn, cwd: s.cwd})
	}
	for _, w := range d.testWait {
		if w.sessionID == "" {
			unnamed = append(unnamed, *w)
		}
	}
	d.tmu.Unlock()
	for _, u := range unnamed {
		id, name := d.connSession(u.conn, u.cwd)
		if id == "" {
			continue
		}
		d.tmu.Lock()
		if s := d.testSlot; s != nil && s.conn == u.conn {
			s.sessionID, s.name = id, name
		}
		for _, w := range d.testWait {
			if w.conn == u.conn {
				w.sessionID, w.name = id, name
			}
		}
		d.tmu.Unlock()
	}
}

// testParallelNow is the parallel count a suite gets on this machine now.
func (d *Daemon) testParallelNow(ownCores float64) int {
	snap := d.SettingsSnapshot()
	load := d.load()
	set := d.workerSettingsWith(snap, "")
	return testParallel(load, set.CPUTarget, d.pendingWorkerCores(load.Total, snap), ownCores)
}

// connSession names the session that owns a local connection's process tree.
// cwd is the folder the caller works in. It picks between the sessions of one
// shared server (OpenCode, Codex), which have one PID. A test-run that maps to
// no session, or to no single one, gives two empty strings.
func (d *Daemon) connSession(lc *localConn, cwd string) (id, name string) {
	if lc == nil {
		return "", ""
	}
	lc.mu.Lock()
	pid := lc.peerPID
	lc.mu.Unlock()
	root := d.callerSession(pid)
	if root <= 1 {
		return "", ""
	}
	type owner struct{ id, name, cwd string }
	var found []owner
	d.mu.Lock()
	for _, ls := range d.sessions {
		if ls.info.PID == root {
			found = append(found, owner{ls.sessionID, firstNonEmpty(ls.info.Name, ls.info.Harness), ls.info.Cwd})
		}
	}
	d.mu.Unlock()
	if len(found) == 0 {
		d.wmu.Lock()
		for _, w := range d.workers {
			if w.pid == root {
				found = append(found, owner{w.sessionID, firstNonEmpty(w.id, w.harness), w.path})
			}
		}
		d.wmu.Unlock()
	}
	if len(found) > 1 {
		var inside []owner
		for _, o := range found {
			if cwd != "" && o.cwd != "" && within(cwd, o.cwd) {
				inside = append(inside, o)
			}
		}
		found = inside
	}
	if len(found) != 1 {
		return "", ""
	}
	return found[0].id, found[0].name
}

// testAdmissionCost is the expected cost of one suite at admission: one core
// and the default worker RAM. Its real parallelism is granted afterwards.
func (d *Daemon) testAdmissionCost(snap settings.Snapshot) WorkerCost {
	ram := uint64(snap.Int("workers.cost_default_ram", settings.Where{}))
	if ram == 0 {
		ram = testAdmissionRAM
	}
	return WorkerCost{RAM: ram, Cores: 1}
}

// testParallel is how many packages a suite may build or test at once: the
// free cores under the CPU target, after the workers that started in the last
// five minutes, at least 1 and with no fixed cap.
//
// The machine figure is its 5-minute average, the same samples the usage view
// and worker admission use. A suite that just ended stays in that average for
// minutes, and the tree that ran it belongs to the calling session, so those
// averaged cores are added back. Only one suite runs per machine and this one
// holds the free slot, so no subtraction for a running suite is needed.
func testParallel(load MachineLoad, target, pendingCores, ownCores float64) int {
	if load.Cores <= 0 {
		return 1
	}
	if target <= 0 {
		target = 75
	}
	free := float64(load.Cores)*(target-load.CPU5)/100 - pendingCores + ownCores
	n := int(math.Floor(free))
	if n < 1 {
		return 1
	}
	return n
}

// callerTreeCores is the averaged CPU, in cores, of the calling session's own
// process tree: the tree that holds the suite it ran before. Crediting that
// share keeps the caller's own finished work from sizing its next suite down.
// Workers it started are still running and still use their CPU, so they are
// not credited. A caller that maps to no session credits nothing.
func (d *Daemon) callerTreeCores(lc *localConn) float64 {
	s := d.cfg.UsageSampler
	if s == nil {
		return 0
	}
	lc.mu.Lock()
	pid := lc.peerPID
	lc.mu.Unlock()
	root := d.callerSession(pid)
	if root <= 0 {
		return 0
	}
	if t, ok := s.Trees()[root]; ok {
		return t.CPU.Avg / 100
	}
	return 0
}

// callerSession walks pid's parents to the first known session or worker root,
// as insideSession does for the owner gate. A pid that maps to no session
// returns 0.
func (d *Daemon) callerSession(pid int) int {
	if pid <= 0 {
		return 0
	}
	roots := map[int]bool{}
	add := func(root int) {
		if root > 1 {
			roots[root] = true
		}
	}
	d.mu.Lock()
	for _, ls := range d.sessions {
		add(ls.info.PID)
	}
	d.mu.Unlock()
	// A worker's process counts from its start, before its plugin says hello.
	d.wmu.Lock()
	for _, w := range d.workers {
		add(w.pid)
	}
	d.wmu.Unlock()
	for p, depth := pid, 0; p > 1 && depth < 64; depth++ {
		if roots[p] {
			return p
		}
		parent, err := parentPID(p)
		if err != nil {
			return 0
		}
		p = parent
	}
	return 0
}

// testTimeout is the merger.test_timeout value for a repo, or its network
// value, or the default.
func (d *Daemon) testTimeout(repo string) time.Duration {
	snap := d.SettingsSnapshot()
	e, err := snap.Resolve("merger.test_timeout", settings.Where{Repo: repo})
	if err == nil {
		var text string
		if json.Unmarshal(e.Value, &text) == nil {
			if dur, err := time.ParseDuration(text); err == nil && dur > 0 {
				return dur
			}
		}
	}
	return testTimeoutDefault
}

// acquireTestSlot asks for the machine's test slot. When it is held, the
// caller is queued and told its place. The caller keeps its local connection
// open while the suite runs; closing it frees the slot.
func (d *Daemon) acquireTestSlot(lc *localConn, cwd string) protocol.TestSlotResult {
	return d.acquireTestSlotWith(lc, cwd, false)
}

func (d *Daemon) acquireTestSlotWith(lc *localConn, cwd string, noStartGap bool) protocol.TestSlotResult {
	host := d.hostName()
	repo := ""
	if cwd != "" {
		repo = d.repo.Lookup(cwd).Project
	}
	timeout := d.testTimeout(repo)
	seconds := int64(timeout / time.Second)
	// A connection that ended frees nothing later, so it gets nothing now.
	gone := protocol.TestSlotResult{TimeoutSeconds: seconds, Hostname: host, Reason: "the connection closed"}
	// The owner is read before tmu: it walks the process tree.
	me := testSlotWaiter{conn: lc}
	me.sessionID, me.name = d.connSession(lc, cwd)
	me.cwd = cwd

	d.tmu.Lock()
	if lc.isClosed() {
		d.tmu.Unlock()
		return gone
	}
	if d.testSlot != nil && d.testSlot.conn == lc {
		parallel := d.testSlot.parallel
		d.tmu.Unlock()
		return protocol.TestSlotResult{Admitted: true, Parallel: parallel, TimeoutSeconds: seconds, Hostname: host}
	}
	pos := d.testQueuePositionLocked(me)
	head := d.testWait[0].conn == lc
	running := d.testSlot != nil
	d.tmu.Unlock()
	if !head || running {
		return protocol.TestSlotResult{Position: pos, TimeoutSeconds: seconds, Hostname: host,
			Reason: testQueueReason(host, running, pos)}
	}

	// The head of the queue asks for room. Admission is first come, first
	// served, so a later request does not go ahead while the head waits.
	d.qmu.Lock()
	var dec Decision
	if noStartGap {
		dec = d.admissionForTestNoGap()
	} else {
		dec = d.admissionForTest()
	}
	d.qmu.Unlock()
	if !dec.OK {
		return protocol.TestSlotResult{Position: pos, TimeoutSeconds: seconds, Hostname: host, Reason: dec.Reason}
	}

	snap := d.SettingsSnapshot()
	parallel := d.testParallelNow(d.callerTreeCores(lc))
	cost := d.testAdmissionCost(snap)
	cost.Cores = float64(parallel)

	d.tmu.Lock()
	if lc.isClosed() {
		d.tmu.Unlock()
		return gone
	}
	if d.testSlot != nil {
		pos = d.testQueuePositionLocked(me)
		running = true
		d.tmu.Unlock()
		return protocol.TestSlotResult{Position: pos, TimeoutSeconds: seconds, Hostname: host,
			Reason: testQueueReason(host, running, pos)}
	}
	d.testSlot = &testSlotState{conn: lc, sessionID: me.sessionID, name: me.name, cwd: me.cwd,
		startedAt: time.Now(), parallel: parallel, cost: cost}
	d.removeTestWaiterLocked(lc)
	d.tmu.Unlock()

	// The suite is a start like a worker start, so the start gap holds.
	d.qmu.Lock()
	d.lastStart = time.Now()
	d.qmu.Unlock()

	d.Logf("test.slot admitted host=%s parallel=%d timeout=%s", host, parallel, timeout)
	return protocol.TestSlotResult{Admitted: true, Parallel: parallel, TimeoutSeconds: seconds, Hostname: host}
}

// testQueueReason says why a suite waits.
func testQueueReason(host string, running bool, pos int) string {
	if running {
		return fmt.Sprintf("a test suite runs on %s", host)
	}
	return fmt.Sprintf("%d test request(s) are ahead on %s", max(pos-1, 0), host)
}

// releaseTestSlot frees the slot of a connection that ended, or takes a
// waiting request out of the queue.
func (d *Daemon) releaseTestSlot(lc *localConn) {
	d.tmu.Lock()
	defer d.tmu.Unlock()
	d.removeTestWaiterLocked(lc)
	if d.testSlot != nil && d.testSlot.conn == lc {
		d.testSlot = nil
		d.Logf("test.slot released host=%s", d.hostName())
	}
}

// testQueuePositionLocked returns the caller's place in the test queue, 1
// first, and remembers it. The caller holds tmu.
func (d *Daemon) testQueuePositionLocked(me testSlotWaiter) int {
	for i, w := range d.testWait {
		if w.conn == me.conn {
			if me.sessionID != "" {
				*w = me
			}
			return i + 1
		}
	}
	d.testWait = append(d.testWait, &me)
	return len(d.testWait)
}

// removeTestWaiterLocked drops a connection from the test queue. The caller
// holds tmu.
func (d *Daemon) removeTestWaiterLocked(lc *localConn) {
	for i, w := range d.testWait {
		if w.conn == lc {
			d.testWait = append(d.testWait[:i], d.testWait[i+1:]...)
			return
		}
	}
}

// testRunStopGrace is how long a test-run gets after SIGTERM to kill its suite
// and leave, before the stop signals it again.
const testRunStopGrace = 5 * time.Second

// endTestRunsOf stops every test-run that session id started, whether it
// holds the machine's test slot or waits for it. test-run turns the signal
// into the kill of its suite's process group and frees the slot when it
// exits. It goes by the session recorded at the request, so it also works
// after the session's harness is gone.
func (d *Daemon) endTestRunsOf(ctx context.Context, id string) {
	if id == "" {
		return
	}
	var conns []*localConn
	d.tmu.Lock()
	for _, w := range d.testWait {
		if w.sessionID == id {
			conns = append(conns, w.conn)
		}
	}
	if d.testSlot != nil && d.testSlot.sessionID == id {
		conns = append(conns, d.testSlot.conn)
	}
	d.tmu.Unlock()
	type run struct {
		pid   int
		token string
	}
	runs := map[run]bool{}
	for _, lc := range conns {
		lc.mu.Lock()
		pid := lc.peerPID
		lc.mu.Unlock()
		if pid <= 1 {
			continue
		}
		if token, live := procToken(pid); live {
			runs[run{pid, token}] = true
		}
	}
	var wg sync.WaitGroup
	for r := range runs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := stopProcess(ctx, r.pid, r.token, testRunStopGrace, true); err != nil {
				d.Logf("session.stop: could not end the test-run of session %s: %v", id, err)
			}
		}()
	}
	wg.Wait()
}

// pendingWorkerCores is the CPU cost of the workers that started in the last
// five minutes: the averages cannot show them yet.
func (d *Daemon) pendingWorkerCores(total uint64, snap settings.Snapshot) float64 {
	now := time.Now()
	type pendingWorker struct{ harness, model string }
	d.wmu.Lock()
	var recent []pendingWorker
	for _, w := range d.workers {
		if age := now.Sub(w.startedAt); age >= 0 && age < pendingLoadWindow {
			recent = append(recent, pendingWorker{w.harness, w.model})
		}
	}
	d.wmu.Unlock()
	var cores float64
	for _, r := range recent {
		cores += d.expectedCostWithSnapshot(r.harness, r.model, total, snap).Cores
	}
	return cores
}
