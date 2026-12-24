package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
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
	sessionID, name, cwd, class string
	startedAt                   time.Time
	parallel                    int
	// cost is what worker admission counts while the suite runs.
	cost WorkerCost
}

// gateDraining reports whether a gate slot is held or waiting in the queue.
func (d *Daemon) gateDraining() bool {
	d.tmu.Lock()
	defer d.tmu.Unlock()
	return d.gateDrainingLocked()
}

// gateDrainingLocked reports whether a gate slot is held or waiting. Caller holds tmu.
func (d *Daemon) gateDrainingLocked() bool {
	if d.testSlot != nil && d.testSlot.class == protocol.SlotClassGate {
		return true
	}
	for _, w := range d.testWait {
		if w.class == protocol.SlotClassGate {
			return true
		}
	}
	return false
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
	// Naming a run whose session registered late may need the gateway. It is
	// rare, and it stops once the run has its ID. A status read must not wait
	// on a silent gateway, so the lookup is bounded and falls back to the
	// local title.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	d.recordTestRunOwners(ctx)
	cancel()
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
	draining := d.gateDrainingLocked()
	d.tmu.Unlock()

	u := &protocol.TestSlotUsage{Held: holder != nil, Draining: draining}
	u.Parallel = d.testParallelNow(0)
	if holder != nil {
		u.Parallel = holder.parallel
		u.HeldBy, u.HeldByName = holder.sessionID, holder.name
		u.Class = holder.class
	}
	for _, w := range waiters {
		u.Queued = append(u.Queued, protocol.TestSlotWaiter{SessionID: w.sessionID, Name: w.name, Class: w.class})
	}
	return u
}

// recordTestRunOwners names the runs that asked before their session had a
// gateway ID. Call it while the harnesses live: the process tree is what shows
// whose each run is. The name comes from the gateway, so a rename shows.
func (d *Daemon) recordTestRunOwners(ctx context.Context) {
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
		name = d.sessionNameOr(ctx, id, name)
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

func normalizeSlotClass(raw string) (string, bool) {
	switch raw {
	case "", protocol.SlotClassGate:
		return protocol.SlotClassGate, true
	case protocol.SlotClassHeavy:
		return protocol.SlotClassHeavy, true
	default:
		return "", false
	}
}

func missingSlotTag(snap settings.Snapshot, nodeID string, requires []string) string {
	if len(requires) == 0 {
		return ""
	}
	var have []string
	if e, err := snap.Resolve("machines.tags", settings.Where{Machine: nodeID}); err == nil {
		_ = json.Unmarshal(e.Value, &have)
	}
	tagSet := make(map[string]bool, len(have))
	for _, t := range have {
		if t = strings.ToLower(strings.TrimSpace(t)); t != "" {
			tagSet[t] = true
		}
	}
	for _, req := range requires {
		if req = strings.TrimSpace(req); req != "" && !tagSet[strings.ToLower(req)] {
			return req
		}
	}
	return ""
}

// acquireTestSlot asks for the machine's test slot. When it is held, the
// caller is queued and told its place. The caller keeps its local connection
// open while the suite runs; closing it frees the slot.
func (d *Daemon) acquireTestSlot(ctx context.Context, lc *localConn, cwd string) protocol.TestSlotResult {
	return d.acquireTestSlotReq(ctx, lc, protocol.TestSlotRequest{Cwd: cwd})
}

func (d *Daemon) acquireTestSlotReq(ctx context.Context, lc *localConn, req protocol.TestSlotRequest) protocol.TestSlotResult {
	return d.acquireTestSlotWith(ctx, lc, req, false)
}

func (d *Daemon) acquireTestSlotWith(ctx context.Context, lc *localConn, req protocol.TestSlotRequest, noStartGap bool) protocol.TestSlotResult {
	host := d.hostName()
	repo := ""
	if req.Cwd != "" {
		repo = d.repo.Lookup(req.Cwd).Project
	}
	timeout := d.testTimeout(repo)
	seconds := int64(timeout / time.Second)
	class, ok := normalizeSlotClass(req.Class)
	if !ok {
		return protocol.TestSlotResult{Rejected: true, TimeoutSeconds: seconds, Hostname: host,
			Reason: fmt.Sprintf("unknown slot class %q (want gate or heavy)", req.Class)}
	}
	snap := d.SettingsSnapshot()
	if missing := missingSlotTag(snap, d.cfg.NodeID, req.Requires); missing != "" {
		return protocol.TestSlotResult{Rejected: true, Class: class, TimeoutSeconds: seconds, Hostname: host,
			Reason: fmt.Sprintf("machine %s lacks required tag %q", host, missing)}
	}
	// A connection that ended frees nothing later, so it gets nothing now.
	gone := protocol.TestSlotResult{Class: class, TimeoutSeconds: seconds, Hostname: host, Reason: "the connection closed"}
	// The owner is read before tmu: it walks the process tree.
	me := testSlotWaiter{conn: lc, cwd: req.Cwd, class: class}
	me.sessionID, me.name = d.connSession(lc, req.Cwd)
	// A process tree names the session, but the local record keeps only the
	// harness title it discovered, which stays behind a rename.
	me.name = d.sessionNameOr(ctx, me.sessionID, me.name)
	if req.Resume {
		return d.resumeTestSlot(lc, me, req.Parallel, snap, seconds, host)
	}

	d.tmu.Lock()
	if lc.isClosed() {
		d.tmu.Unlock()
		return gone
	}
	if d.testSlot != nil && d.testSlot.conn == lc {
		parallel := d.testSlot.parallel
		slotClass := d.testSlot.class
		d.tmu.Unlock()
		return protocol.TestSlotResult{Admitted: true, Class: slotClass, Parallel: parallel, TimeoutSeconds: seconds, Hostname: host}
	}
	wasDraining := d.gateDrainingLocked()
	pos := d.testQueuePositionLocked(me)
	head := d.testWait[0].conn == lc
	running := d.testSlot != nil
	nowDraining := d.gateDrainingLocked()
	d.tmu.Unlock()
	if wasDraining != nowDraining {
		d.goBackground(d.reportRoom)
	}
	if !head || running {
		return protocol.TestSlotResult{Position: pos, Class: class, TimeoutSeconds: seconds, Hostname: host,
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
		return protocol.TestSlotResult{Position: pos, Class: class, TimeoutSeconds: seconds, Hostname: host, Reason: dec.Reason}
	}

	snap = d.SettingsSnapshot()
	parallel := d.testParallelNow(d.callerTreeCores(lc))
	cost := d.testAdmissionCost(snap)
	cost.Cores = float64(parallel)

	d.tmu.Lock()
	if lc.isClosed() {
		d.tmu.Unlock()
		return gone
	}
	if d.testSlot != nil || len(d.testWait) == 0 || d.testWait[0].conn != lc {
		wasDraining = d.gateDrainingLocked()
		pos = d.testQueuePositionLocked(me)
		running = d.testSlot != nil
		nowDraining = d.gateDrainingLocked()
		d.tmu.Unlock()
		if wasDraining != nowDraining {
			d.goBackground(d.reportRoom)
		}
		return protocol.TestSlotResult{Position: pos, Class: class, TimeoutSeconds: seconds, Hostname: host,
			Reason: testQueueReason(host, running, pos)}
	}
	wasDraining = d.gateDrainingLocked()
	d.testSlot = &testSlotState{conn: lc, sessionID: me.sessionID, name: me.name, cwd: me.cwd, class: class,
		startedAt: time.Now(), parallel: parallel, cost: cost}
	d.removeTestWaiterLocked(lc)
	nowDraining = d.gateDrainingLocked()
	d.tmu.Unlock()
	if wasDraining != nowDraining {
		d.goBackground(d.reportRoom)
	}

	// The suite is a start like a worker start, so the start gap holds.
	d.qmu.Lock()
	d.lastStart = time.Now()
	d.qmu.Unlock()

	d.Logf("test.slot admitted host=%s class=%s parallel=%d timeout=%s", host, class, parallel, timeout)
	return protocol.TestSlotResult{Admitted: true, Class: class, Parallel: parallel, TimeoutSeconds: seconds, Hostname: host}
}

// resumeTestSlot gives the slot to a suite that already runs. The daemon that
// admitted it restarted, and the slot lived on the connection that broke. The
// suite cannot wait in a queue: it runs, and the next suite must wait for it
// as before. The slot is taken when no other suite holds it, whatever the
// queue. A suite that asks while another one holds the slot (a queued suite
// was admitted first) keeps running without a slot, and is told so.
func (d *Daemon) resumeTestSlot(lc *localConn, me testSlotWaiter, parallel int, snap settings.Snapshot, seconds int64, host string) protocol.TestSlotResult {
	parallel = max(parallel, 1)
	cost := d.testAdmissionCost(snap)
	cost.Cores = float64(parallel)

	d.tmu.Lock()
	if lc.isClosed() {
		d.tmu.Unlock()
		return protocol.TestSlotResult{Class: me.class, TimeoutSeconds: seconds, Hostname: host, Reason: "the connection closed"}
	}
	if d.testSlot != nil {
		held := d.testSlot.conn == lc
		slotClass, slotParallel := d.testSlot.class, d.testSlot.parallel
		d.tmu.Unlock()
		if held {
			return protocol.TestSlotResult{Admitted: true, Class: slotClass, Parallel: slotParallel, TimeoutSeconds: seconds, Hostname: host}
		}
		return protocol.TestSlotResult{Class: me.class, TimeoutSeconds: seconds, Hostname: host,
			Reason: fmt.Sprintf("a test suite already holds the slot on %s", host)}
	}
	wasDraining := d.gateDrainingLocked()
	d.removeTestWaiterLocked(lc)
	d.testSlot = &testSlotState{conn: lc, sessionID: me.sessionID, name: me.name, cwd: me.cwd, class: me.class,
		startedAt: time.Now(), parallel: parallel, cost: cost}
	nowDraining := d.gateDrainingLocked()
	d.tmu.Unlock()
	if wasDraining != nowDraining {
		d.goBackground(d.reportRoom)
	}
	d.Logf("test.slot resumed host=%s class=%s parallel=%d", host, me.class, parallel)
	return protocol.TestSlotResult{Admitted: true, Class: me.class, Parallel: parallel, TimeoutSeconds: seconds, Hostname: host}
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
	wasDraining := d.gateDrainingLocked()
	d.removeTestWaiterLocked(lc)
	if d.testSlot != nil && d.testSlot.conn == lc {
		d.testSlot = nil
		d.Logf("test.slot released host=%s", d.hostName())
	}
	nowDraining := d.gateDrainingLocked()
	d.tmu.Unlock()
	if wasDraining != nowDraining {
		d.goBackground(d.reportRoom)
	}
}

// testQueuePositionLocked returns the caller's place in the test queue, 1
// first, and remembers it. Gate waiters jump ahead of heavy waiters. The
// caller holds tmu.
func (d *Daemon) testQueuePositionLocked(me testSlotWaiter) int {
	for i, w := range d.testWait {
		if w.conn == me.conn {
			if me.sessionID != "" {
				*w = me
			}
			return i + 1
		}
	}
	if me.class == protocol.SlotClassGate {
		idx := len(d.testWait)
		for i, w := range d.testWait {
			if w.class != protocol.SlotClassGate {
				idx = i
				break
			}
		}
		d.testWait = append(d.testWait, nil)
		copy(d.testWait[idx+1:], d.testWait[idx:])
		d.testWait[idx] = &me
		return idx + 1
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
