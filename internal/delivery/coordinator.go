package delivery

// The coordinator drives the step tasks the store records: it decides what to
// hand out now and what waits in a quiet window, and it wakes an offline owner.
// The store owns the SQL; the coordinator owns timing.

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

const defaultStepTaskQuietWindow = 10 * time.Second
const defaultStepTaskRecentWindow = 30 * time.Second
const defaultStepTaskBatchCap = 25

// Let the writer serve other work between passes when reports keep arriving.
const dispatchCoalesceWindow = 250 * time.Millisecond

// handbackHold is how long a caller's batch waits for the done notice of a
// hand-back that has submitted its change, so both arrive as one message.
const handbackHold = 30 * time.Second

// CoordDeps are the gateway callbacks the coordinator calls back into. Each
// config or send callback reads the gateway's live field when it runs, so a
// test hook set after start is still seen.
type CoordDeps struct {
	QuietWindow  func() time.Duration
	RecentWindow func() time.Duration
	BatchCap     func() int
	// OnBatchFlushed is a test hook, called after a batch leaves the map and
	// before its message is stored, to reproduce a dispatch that overlaps the
	// quiet-window flush.
	OnBatchFlushed func(session string)

	LogLine   func(event string, kv ...any)
	StartLoop func(name string) func()

	SessionNode     func(sessionID string) (string, error)
	AgentStored     func(sessionID string) (protocol.AgentView, bool, error)
	DispatchPending func(ctx context.Context, nodeID string, includeDispatched bool)
	// Dispatch hands one stored notice to the gateway, which sends it to the
	// notice's session.
	Dispatch    func(ctx context.Context, m protocol.Message) bool
	WakeSession func(ctx context.Context, a protocol.AgentView)
}

// Coordinator drives the step tasks of one store.
type Coordinator struct {
	store *Store
	deps  CoordDeps

	dispatchRuns atomic.Int64

	dispatchOnce     sync.Once
	dispatchStopOnce sync.Once
	dispatchWake     chan struct{}
	dispatchJobs     chan dispatchJob
	dispatchStop     chan struct{}
	dispatchDone     chan struct{}
	dispatchCtx      context.Context
	dispatchCancel   context.CancelFunc

	stepBatchesMu sync.Mutex
	stepBatches   map[string]*stepTaskBatch
	stepBatchGen  uint64 // under stepBatchesMu
	// handbacks holds the done notices still to come, by worker session.
	handbacks map[string]pendingHandback // under stepBatchesMu
}

type dispatchJob struct {
	ctx  context.Context
	done chan struct{}
}

// NewCoordinator makes a coordinator over store. Its deps are the gateway
// callbacks it drives.
func NewCoordinator(store *Store, deps CoordDeps) *Coordinator {
	ctx, cancel := context.WithCancel(context.Background())
	return &Coordinator{store: store, deps: deps, stepBatches: make(map[string]*stepTaskBatch),
		dispatchWake: make(chan struct{}, 1), dispatchJobs: make(chan dispatchJob),
		dispatchStop: make(chan struct{}), dispatchDone: make(chan struct{}), dispatchCtx: ctx, dispatchCancel: cancel}
}

func (c *Coordinator) logLine(event string, kv ...any) {
	if c.deps.LogLine != nil {
		c.deps.LogLine(event, kv...)
	}
}

func (c *Coordinator) quietWindow() time.Duration {
	if c.deps.QuietWindow != nil {
		if d := c.deps.QuietWindow(); d > 0 {
			return d
		}
	}
	return defaultStepTaskQuietWindow
}

func (c *Coordinator) recentWindow() time.Duration {
	if c.deps.RecentWindow != nil {
		if d := c.deps.RecentWindow(); d > 0 {
			return d
		}
	}
	return defaultStepTaskRecentWindow
}

func (c *Coordinator) batchCap() int {
	if c.deps.BatchCap != nil {
		if n := c.deps.BatchCap(); n > 0 {
			return n
		}
	}
	return defaultStepTaskBatchCap
}

// deliver hands one stored notice to the gateway's dispatch.
func (c *Coordinator) deliver(ctx context.Context, m protocol.Message) {
	if m.ID == "" || c.deps.Dispatch == nil {
		return
	}
	c.deps.Dispatch(ctx, m)
}

type stepTaskBatch struct {
	session string
	targets []TaskTarget
	timer   *time.Timer
	// timerGen names the quiet-window timer that is armed now. A timer that
	// had already fired when a newer task re-armed it still runs its callback;
	// the callback sees an old generation and does nothing, so a task that
	// just joined the batch waits a full quiet window.
	timerGen uint64
}

type pendingHandback struct {
	caller string
	until  time.Time
}

func (c *Coordinator) expectHandback(worker, caller string) {
	c.stepBatchesMu.Lock()
	defer c.stepBatchesMu.Unlock()
	if c.handbacks == nil {
		c.handbacks = make(map[string]pendingHandback)
	}
	c.handbacks[worker] = pendingHandback{caller: caller, until: time.Now().Add(handbackHold)}
}

func (c *Coordinator) dropHandback(worker string) {
	c.stepBatchesMu.Lock()
	defer c.stepBatchesMu.Unlock()
	delete(c.handbacks, worker)
}

// handbackWait is how long the session's batch still waits for a done notice.
// The caller holds stepBatchesMu.
func (c *Coordinator) handbackWait(session string) (wait time.Duration) {
	for worker, h := range c.handbacks {
		left := time.Until(h.until)
		if left <= 0 {
			delete(c.handbacks, worker)
		} else if h.caller == session {
			wait = max(wait, left)
		}
	}
	return wait
}

// armBatch starts or restarts the batch's timer. The caller holds
// stepBatchesMu.
func (c *Coordinator) armBatch(b *stepTaskBatch, wait time.Duration) {
	if b.timer != nil {
		b.timer.Stop()
	}
	c.stepBatchGen++
	gen, session := c.stepBatchGen, b.session
	b.timerGen = gen
	b.timer = time.AfterFunc(wait, func() {
		c.FlushStepTasksArmed(session, gen)
	})
}

// FlushHandback is for the done notice of worker's hand-back, which is about
// to leave for session: it ends the wait and stores the batched tasks of that
// change, returning them so the caller can fold them into the notice. The
// tasks of other changes stay batched.
func (c *Coordinator) FlushHandback(session, worker, change string) []protocol.Message {
	var out []protocol.Message
	// The done notice can arrive before the requested pass has collected its
	// tasks. Keep the hand-back held while preparing this change's tasks, so a
	// concurrent pass cannot send them separately.
	c.stepBatchesMu.Lock()
	h, waiting := c.handbacks[worker]
	c.stepBatchesMu.Unlock()
	if waiting && h.caller == session && change != "" {
		leads, err := CallerLeadsJSON(c.store.db, c.store.deps.MergerLeads)
		if err == nil {
			var targets []TaskTarget
			targets, err = c.stepTaskTargets(leads, change, session)
			if err == nil {
				out = append(out, c.storeStepTaskBatch(targets)...)
			}
		}
		if err != nil {
			c.logLine("error", "where", "hand-back step targets", "err", err)
		}
	}
	c.stepBatchesMu.Lock()
	delete(c.handbacks, worker)
	b := c.stepBatches[session]
	if b == nil {
		c.stepBatchesMu.Unlock()
		return out
	}
	var toSend, kept []TaskTarget
	for _, t := range b.targets {
		if t.id == change {
			toSend = append(toSend, t)
		} else {
			kept = append(kept, t)
		}
	}
	b.targets = kept
	if len(kept) == 0 {
		if b.timer != nil {
			b.timer.Stop()
		}
		delete(c.stepBatches, session)
	}
	c.stepBatchesMu.Unlock()

	if len(toSend) == 0 {
		return out
	}
	if c.deps.OnBatchFlushed != nil {
		c.deps.OnBatchFlushed(session)
	}
	return append(out, c.storeStepTaskBatch(toSend)...)
}

func targetInBatch(list []TaskTarget, t TaskTarget) bool {
	for _, x := range list {
		if x.id == t.id && x.revision == t.revision && x.ref == t.ref && x.session == t.session {
			return true
		}
	}
	return false
}

// FlushStepTasks sends the session's batch now.
func (c *Coordinator) FlushStepTasks(session string) {
	c.FlushStepTasksArmed(session, 0)
}

// FlushStepTasksArmed is FlushStepTasks for a quiet-window timer. It sends
// the batch only while that timer is the one armed on it (gen 0 sends
// always). A timer that fired just before a new task re-armed the batch is
// stale: sending then would cut the burst in two. While a done notice is still
// to come, the timer waits for it.
func (c *Coordinator) FlushStepTasksArmed(session string, gen uint64) {
	c.FlushStepTasksArmedContext(context.Background(), session, gen)
}

// FlushStepTasksArmedContext is FlushStepTasksArmed for a caller's context.
func (c *Coordinator) FlushStepTasksArmedContext(ctx context.Context, session string, gen uint64) {
	c.stepBatchesMu.Lock()
	if c.stepBatches == nil {
		c.stepBatchesMu.Unlock()
		return
	}
	b, ok := c.stepBatches[session]
	if ok && gen != 0 && b.timerGen != gen {
		c.stepBatchesMu.Unlock()
		return
	}
	if !ok || len(b.targets) == 0 {
		delete(c.stepBatches, session)
		c.stepBatchesMu.Unlock()
		return
	}
	if gen != 0 {
		if wait := c.handbackWait(session); wait > 0 {
			c.armBatch(b, wait)
			c.stepBatchesMu.Unlock()
			return
		}
	}
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	toSend := b.targets
	delete(c.stepBatches, session)
	c.stepBatchesMu.Unlock()

	if c.deps.OnBatchFlushed != nil {
		c.deps.OnBatchFlushed(session)
	}
	c.sendStepTaskBatch(ctx, toSend)
}

// FlushStepTaskBatches sends every batch now.
func (c *Coordinator) FlushStepTaskBatches() {
	c.stepBatchesMu.Lock()
	if c.stepBatches == nil {
		c.stepBatchesMu.Unlock()
		return
	}
	var sessions []string
	for s := range c.stepBatches {
		sessions = append(sessions, s)
	}
	c.stepBatchesMu.Unlock()

	for _, s := range sessions {
		c.FlushStepTasks(s)
	}
}

func (c *Coordinator) sendStepTaskBatch(ctx context.Context, targets []TaskTarget) {
	for _, m := range c.storeStepTaskBatch(targets) {
		c.deliver(ctx, m)
	}
}

// storeStepTaskBatch writes the step task notices of targets, in chunks of the
// batch cap, and returns the stored messages.
func (c *Coordinator) storeStepTaskBatch(targets []TaskTarget) []protocol.Message {
	if len(targets) == 0 {
		return nil
	}
	var out []protocol.Message
	limit := c.batchCap()
	for len(targets) > 0 {
		n := len(targets)
		if n > limit {
			n = limit
		}
		chunk := targets[:n]
		targets = targets[n:]
		m, err := c.store.StoreStepTaskMessagesInternal(chunk, true)
		if err != nil {
			c.logLine("error", "where", "step task message", "err", err)
			continue
		}
		if m.ID != "" {
			out = append(out, m)
			c.logStepSent(chunk)
		}
	}
	return out
}

// logStepSent logs that the gateway sent step work by itself.
func (c *Coordinator) logStepSent(targets []TaskTarget) {
	if len(targets) == 0 {
		return
	}
	if len(targets) == 1 {
		c.logLine("delivery.step_dispatched", "change", targets[0].id, "step", targets[0].ref.String())
		return
	}
	c.logLine("delivery.step_dispatched", "count", len(targets))
}

// DispatchStepTasks writes system notifications per eligible session.
func (c *Coordinator) DispatchStepTasks(ctx context.Context) {
	c.dispatchAndWait(ctx)
}

// RequestStepTasks schedules a pass after the caller's store operation returns.
// A pending request already covers any number of later requests.
func (c *Coordinator) RequestStepTasks() {
	c.startDispatcher()
	select {
	case <-c.dispatchStop:
	case c.dispatchWake <- struct{}{}:
	default:
	}
}

func (c *Coordinator) startDispatcher() {
	c.dispatchOnce.Do(func() { go c.runDispatcher() })
}

func (c *Coordinator) runDispatcher() {
	defer close(c.dispatchDone)
	timer := time.NewTimer(dispatchCoalesceWindow)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()
	var cooldown <-chan time.Time
	pending := false
	arm := func() {
		timer.Reset(dispatchCoalesceWindow)
		cooldown = timer.C
	}
	for {
		select {
		case <-c.dispatchStop:
			return
		case <-c.dispatchWake:
			pending = true
		case <-cooldown:
			cooldown = nil
		case job := <-c.dispatchJobs:
			// This pass covers requests already committed before it starts.
			pending = false
			select {
			case <-c.dispatchWake:
			default:
			}
			ctx, cancel := context.WithCancel(job.ctx)
			stop := context.AfterFunc(c.dispatchCtx, cancel)
			c.dispatchPass(ctx)
			stop()
			cancel()
			close(job.done)
			if cooldown != nil {
				timer.Stop()
			}
			arm()
		}
		if pending && cooldown == nil {
			pending = false
			c.dispatchPass(c.dispatchCtx)
			arm()
		}
	}
}

func (c *Coordinator) dispatchAndWait(ctx context.Context) {
	c.startDispatcher()
	job := dispatchJob{ctx: ctx, done: make(chan struct{})}
	select {
	case c.dispatchJobs <- job:
	case <-c.dispatchStop:
		return
	case <-ctx.Done():
		return
	}
	select {
	case <-job.done:
	case <-c.dispatchStop:
	case <-ctx.Done():
	}
}

// dispatchStepTasks writes system notifications per eligible session.
// Tasks are coalesced into batches per recipient when the session has recent activity.
func (c *Coordinator) dispatchPass(ctx context.Context) {
	c.dispatchRuns.Add(1)
	if c.deps.StartLoop != nil {
		defer c.deps.StartLoop("dispatchStepTasks")()
	}
	// End tasks the change's state has already made unreportable before
	// choosing what to hand out.
	if err := c.store.RetireObsoleteStepTasks(); err != nil {
		c.logLine("error", "where", "retire obsolete step tasks", "err", err)
	}
	leads, err := CallerLeadsJSON(c.store.db, c.store.deps.MergerLeads)
	if err != nil {
		c.logLine("error", "where", "caller leads", "err", err)
		return
	}
	ctx = context.WithValue(ctx, CallerLeadsKey{}, leads)
	c.WakeOfflineStepOwners(ctx, leads)
	targets, err := c.stepTaskTargets(leads, "", "")
	if err != nil {
		c.logLine("error", "where", "step task targets", "err", err)
		return
	}

	// A task with a live notice is not handed out again.
	groups := map[string][]TaskTarget{}
	for _, target := range targets {
		recorded, err := c.store.StepMessageRecorded(target)
		if err != nil || recorded {
			continue
		}
		groups[target.session] = append(groups[target.session], target)
	}

	recentBySession := map[string]bool{}
	for session := range groups {
		recent, _ := c.store.SessionHasRecentStepMessage(session, c.recentWindow())
		recentBySession[session] = recent
	}

	limit := c.batchCap()
	quiet := c.quietWindow()

	var urgentTargets []TaskTarget
	var immediateSingle []TaskTarget
	var immediateBatches [][]TaskTarget
	var timerSchedules []string

	c.stepBatchesMu.Lock()
	if c.stepBatches == nil {
		c.stepBatches = make(map[string]*stepTaskBatch)
	}

	for session, group := range groups {
		var batchable []TaskTarget
		for _, t := range group {
			if t.urgent {
				urgentTargets = append(urgentTargets, t)
			} else {
				batchable = append(batchable, t)
			}
		}

		if len(batchable) == 0 {
			continue
		}

		recent := recentBySession[session]
		b, hasBatch := c.stepBatches[session]

		// A hand-back's caller task waits to join its done notice. The timer
		// still sends the task if no notice follows.
		if c.handbackWait(session) == 0 && !recent && (!hasBatch || len(b.targets) == 0) {
			if len(batchable) == 1 {
				immediateSingle = append(immediateSingle, batchable[0])
			} else {
				immediateBatches = append(immediateBatches, batchable)
			}
			continue
		}

		if !hasBatch {
			b = &stepTaskBatch{session: session}
			c.stepBatches[session] = b
		}
		for _, t := range batchable {
			if !targetInBatch(b.targets, t) {
				b.targets = append(b.targets, t)
			}
		}
		for len(b.targets) >= limit {
			chunk := b.targets[:limit]
			b.targets = b.targets[limit:]
			immediateBatches = append(immediateBatches, chunk)
		}
		if len(b.targets) == 0 {
			if b.timer != nil {
				b.timer.Stop()
				b.timer = nil
			}
			delete(c.stepBatches, session)
		} else {
			timerSchedules = append(timerSchedules, session)
		}
	}

	for _, session := range timerSchedules {
		if b := c.stepBatches[session]; b != nil {
			c.armBatch(b, quiet)
		}
	}
	c.stepBatchesMu.Unlock()

	for _, t := range urgentTargets {
		m, err := c.store.StoreStepTaskMessagesInternal([]TaskTarget{t}, false)
		if err != nil {
			c.logLine("error", "where", "step task message", "err", err)
			continue
		}
		_ = c.store.ClearTaskUrgent(t)
		if m.ID != "" {
			c.deliver(ctx, m)
			c.logStepSent([]TaskTarget{t})
		}
	}
	for _, t := range immediateSingle {
		m, err := c.store.StoreStepTaskMessagesInternal([]TaskTarget{t}, false)
		if err != nil {
			c.logLine("error", "where", "step task message", "err", err)
			continue
		}
		if m.ID != "" {
			c.deliver(ctx, m)
			c.logStepSent([]TaskTarget{t})
		}
	}
	for _, chunk := range immediateBatches {
		c.sendStepTaskBatch(ctx, chunk)
	}
}

func (c *Coordinator) stepTaskTargets(leads, change, session string) ([]TaskTarget, error) {
	// Who a caller's step is offered to depends on the task alone, and finding
	// it reads the live sessions. MATERIALIZED finds it once per task, not once
	// for each online session the task is compared with.
	holders := CallerHoldersSQL
	args := []any{leads}
	if change != "" {
		holders = strings.TrimSuffix(holders, ")") + ` WHERE t.change_id=?)`
		args = append(args, change)
	}
	query := `WITH ` + holders + `, offered AS MATERIALIZED (SELECT t.rowid AS task,` + CallerLiveSession + ` AS session
		FROM delivery_step_tasks t CROSS JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
		JOIN holders h ON h.task=t.rowid WHERE t.claimed_by='' AND t.owner_node=?)
		SELECT t.change_id,t.revision,t.step,t.for_step,t.after_merge,t.owner_node,s.id,t.urgent
		FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
		JOIN sessions s ON s.online=1 AND s.worker=''
		WHERE t.claimed_by='' AND c.state IN ('open','merged')
		AND ((t.owner_node='/merger' AND ` + mergerSessionSQL("s") + `) OR (t.owner_node=? AND s.id=(SELECT f.session FROM offered f WHERE f.task=t.rowid)) OR ` + sessionRepoSQL + `=t.owner_node OR
		 (t.owner_node=? AND EXISTS(SELECT 1 FROM json_each(t.delegates) a WHERE a.value=` + sessionRepoSQL + ` OR a.value='agent:'||COALESCE(s.agent_id,''))))
		AND s.harness NOT IN ('owner','bot','cto')
        AND NOT EXISTS (SELECT 1 FROM messages m
        WHERE m.id=` + SessionNoticeSQL + ` AND m.state<>'expired')`
	args = append(args, callerTaskOwner, callerTaskOwner, delegateTaskOwner)
	if change != "" {
		query += ` AND t.change_id=? AND s.id=?`
		args = append(args, change, session)
	}
	rows, err := c.store.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	var targets []TaskTarget
	for rows.Next() {
		var target TaskTarget
		var after int
		var urgentInt int
		if err = rows.Scan(&target.id, &target.revision, &target.ref.Step, &target.ref.For, &after, &target.owner, &target.session, &urgentInt); err != nil {
			break
		}
		target.ref.AfterMerge = after != 0
		target.urgent = urgentInt != 0
		targets = append(targets, target)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return nil, err
	}

	return targets, nil
}

// SwapDispatchRuns returns how many dispatch passes ran since the last call.
func (c *Coordinator) SwapDispatchRuns() int64 { return c.dispatchRuns.Swap(0) }

// SetDispatchRuns seeds the pass counter, for a test that checks the
// slow-pass log line.
func (c *Coordinator) SetDispatchRuns(n int64) { c.dispatchRuns.Store(n) }

// PendingBatch reports the armed timer generation and the number of tasks
// waiting in a session's batch.
func (c *Coordinator) PendingBatch(session string) (timerGen uint64, waiting int) {
	c.stepBatchesMu.Lock()
	defer c.stepBatchesMu.Unlock()
	if b := c.stepBatches[session]; b != nil {
		return b.timerGen, len(b.targets)
	}
	return 0, 0
}

// Close stops every pending quiet-window timer and clears the batches.
func (c *Coordinator) Close() {
	c.startDispatcher()
	c.dispatchStopOnce.Do(func() { close(c.dispatchStop); c.dispatchCancel() })
	<-c.dispatchDone
	c.stepBatchesMu.Lock()
	for _, b := range c.stepBatches {
		if b.timer != nil {
			b.timer.Stop()
		}
	}
	c.stepBatches = nil
	c.stepBatchesMu.Unlock()
}

// WakeOfflineStepOwners asks only the recorded merger or the change's caller
// to resume. Project and delegate owners can have many old sessions, so their
// tasks wait for an online session. No notice is created until discovery brings
// a session online, so its accumulated ready tasks arrive in one batch.
func (c *Coordinator) WakeOfflineStepOwners(ctx context.Context, snapshot ...string) {
	leads, err := CallerLeadsJSON(c.store.db, c.store.deps.MergerLeads, snapshot...)
	if err != nil {
		c.logLine("error", "where", "offline step holders", "err", err)
		return
	}
	// Each task names the one session to wake, so it is read by id. Joining on
	// online=0 paired every task with every offline session ever stored.
	rows, err := c.store.db.Query(`WITH `+CallerHoldersSQL+` SELECT DISTINCT s.id,t.change_id
  FROM delivery_step_tasks t CROSS JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
  JOIN holders h ON h.task=t.rowid CROSS JOIN sessions s ON s.id=CASE t.owner_node WHEN ? THEN (SELECT pm.merger_session FROM repos pm WHERE pm.id=c.project)
   ELSE h.id END
  WHERE t.claimed_by=''
  AND s.online=0 AND s.harness IN ('claude','codex','opencode','agy') AND s.worker=''
  AND ((t.after_merge=0 AND c.state='open') OR (t.after_merge=1 AND c.state='merged'))
  AND (t.owner_node=? OR (t.owner_node=? AND NOT `+CallerHolderLive+`))
  AND NOT EXISTS (SELECT 1 FROM messages m
   WHERE m.id=`+SessionNoticeSQL+` AND m.state<>'expired')`, leads, mergerTaskOwner, mergerTaskOwner, callerTaskOwner)
	if err != nil {
		c.logLine("error", "where", "offline step owners", "err", err)
		return
	}
	// The rows hold a read connection. AgentStored reads on the same pool, so
	// every row is read and the rows closed before the first wake: otherwise a
	// one-connection pool waits for the connection its own rows hold.
	var ids []string
	for rows.Next() {
		var id, change string
		if err = rows.Scan(&id, &change); err != nil {
			break
		}
		ids = append(ids, id)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		c.logLine("error", "where", "offline step owners", "err", err)
		return
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		if c.deps.AgentStored == nil || c.deps.WakeSession == nil {
			continue
		}
		a, ok, err := c.deps.AgentStored(id)
		if err != nil {
			c.logLine("error", "where", "offline step owner", "err", err)
			continue
		}
		if ok {
			c.deps.WakeSession(ctx, a)
		}
	}
}
