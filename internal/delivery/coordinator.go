package delivery

// The coordinator drives the step tasks the store records: it decides what to
// hand out now, what waits in a quiet window, and what a stuck or offline
// owner is told. The store owns the SQL; the coordinator owns timing.

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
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
	// WakeTimeout is how long a caller escalation waits for a woke agent.
	WakeTimeout time.Duration

	LogLine   func(event string, kv ...any)
	StartLoop func(name string) func()

	SessionNode     func(sessionID string) (string, error)
	AgentStored     func(sessionID string) (protocol.AgentView, bool, error)
	DispatchPending func(ctx context.Context, nodeID string, includeDispatched bool)
	Dispatch        func(ctx context.Context, m protocol.Message) bool
	WakeSession     func(ctx context.Context, a protocol.AgentView)
	WakeInFlight    func(session string) bool
	// DueNudgeSessions lists the sessions a pass flushes for: due step
	// reminders and stuck tasks.
	DueNudgeSessions func(stuck time.Duration, snapshot ...string) (map[string]bool, error)
	BeginNudgeBatch  func(ctx context.Context, seed protocol.Message) (context.Context, func())
	DispatchNudge    func(ctx context.Context, m protocol.Message)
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

	waitingLog waitingLog
}

type dispatchJob struct {
	ctx  context.Context
	seed protocol.Message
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

func (c *Coordinator) dispatchNudge(ctx context.Context, m protocol.Message) {
	if c.deps.DispatchNudge != nil {
		c.deps.DispatchNudge(ctx, m)
	}
}

func (c *Coordinator) beginNudgeBatch(ctx context.Context, seed protocol.Message) (context.Context, func()) {
	if c.deps.BeginNudgeBatch == nil {
		return ctx, func() {}
	}
	return c.deps.BeginNudgeBatch(ctx, seed)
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

func (c *Coordinator) awaitsHandback(session string) bool {
	c.stepBatchesMu.Lock()
	defer c.stepBatchesMu.Unlock()
	return c.handbackWait(session) > 0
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
// to leave for session: it ends the wait and sends the batched tasks of that
// change. The tasks of other changes stay batched.
func (c *Coordinator) FlushHandback(ctx context.Context, session, worker, change string) {
	// The done notice can arrive before the requested pass has collected its
	// tasks. Keep the hand-back held while preparing this change's tasks, so a
	// concurrent pass cannot send them separately.
	c.stepBatchesMu.Lock()
	h, waiting := c.handbacks[worker]
	c.stepBatchesMu.Unlock()
	if waiting && h.caller == session && change != "" {
		leads, err := CallerLeadsJSON(c.store.db, c.store.deps.MergerLeads)
		if err == nil {
			cutoff := c.store.StepReminderCutoff()
			candidateCutoff := cutoff
			if candidateCutoff != 0 {
				candidateCutoff += int64(c.store.deps.NudgeLookahead)
			}
			var targets []TaskTarget
			targets, err = c.stepTaskTargets(leads, candidateCutoff, change, session)
			if err == nil {
				held := c.store.CallerOnlyHold(cutoff)
				ready := targets[:0]
				for _, target := range targets {
					if target.urgent || !held.Holds(target.id, target.owner, target.createdAt, target.session) {
						ready = append(ready, target)
					}
				}
				c.sendStepTaskBatch(ctx, ready)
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
		return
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
		return
	}
	if c.deps.OnBatchFlushed != nil {
		c.deps.OnBatchFlushed(session)
	}
	c.sendStepTaskBatch(ctx, toSend)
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
	if len(targets) == 0 {
		return
	}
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
			c.dispatchNudge(ctx, m)
			c.logStepSent(chunk)
		}
	}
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
	c.dispatchAndWait(ctx, protocol.Message{})
}

// DispatchStepTasksWithSeed is DispatchStepTasks for a message that is
// already stored, so the pass folds it into the same nudge batch.
func (c *Coordinator) DispatchStepTasksWithSeed(ctx context.Context, m protocol.Message) {
	c.dispatchAndWait(ctx, m)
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
			c.dispatchPass(ctx, job.seed)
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
			c.dispatchPass(c.dispatchCtx, protocol.Message{})
			arm()
		}
	}
}

func (c *Coordinator) dispatchAndWait(ctx context.Context, seed protocol.Message) {
	c.startDispatcher()
	job := dispatchJob{ctx: ctx, seed: seed, done: make(chan struct{})}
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
// Tasks are coalesced into batches per recipient when the session has recent activity
// or reported the step before it.
func (c *Coordinator) dispatchPass(ctx context.Context, seed protocol.Message) {
	ctx, flush := c.beginNudgeBatch(ctx, seed)
	defer flush()

	c.dispatchRuns.Add(1)
	if c.deps.StartLoop != nil {
		defer c.deps.StartLoop("dispatchStepTasks")()
	}
	// End tasks the change's state has already made unreportable before
	// choosing what to hand out; their notices must not become reminders.
	if err := c.store.RetireObsoleteStepTasks(); err != nil {
		c.logLine("error", "where", "retire obsolete step tasks", "err", err)
	}
	stuckLimit := 12 * time.Hour
	if c.store.deps.Settings != nil {
		if snap, err := c.store.deps.Settings(); err == nil {
			stuckLimit = snap.Duration("delivery.step_stuck", settings.Where{})
		}
	}
	reminderCutoff := c.store.StepReminderCutoff()

	leads, err := CallerLeadsJSON(c.store.db, c.store.deps.MergerLeads)
	if err != nil {
		c.logLine("error", "where", "caller leads", "err", err)
		return
	}
	ctx = context.WithValue(ctx, CallerLeadsKey{}, leads)
	c.WakeOfflineStepOwners(ctx, reminderCutoff, leads)
	c.EscalateCallerSteps(ctx, stuckLimit)
	c.SyncWaitingWorkAsks(leads)
	candidateCutoff := reminderCutoff
	if candidateCutoff != 0 {
		candidateCutoff += int64(c.store.deps.NudgeLookahead)
	}
	targets, err := c.stepTaskTargets(leads, candidateCutoff, "", "")
	if err != nil {
		c.logLine("error", "where", "step task targets", "err", err)
		return
	}

	dueSessions := map[string]bool{}
	if c.deps.DueNudgeSessions != nil {
		due, derr := c.deps.DueNudgeSessions(stuckLimit, leads)
		if derr != nil {
			c.logLine("error", "where", "nudge due sessions", "err", derr)
			return
		}
		dueSessions = due
	}
	forceFlush := map[string]bool{}
	for session := range dueSessions {
		forceFlush[session] = true
	}
	if seed.ID != "" {
		forceFlush[seed.To] = true
		dueSessions[seed.To] = true
	}
	held := c.store.CallerOnlyHold(reminderCutoff)
	candidates := map[string][]TaskTarget{}
	horizon := c.store.now().Add(c.store.deps.NudgeLookahead)
	futureCutoff := reminderCutoff
	if futureCutoff != 0 {
		futureCutoff += int64(c.store.deps.NudgeLookahead)
	}
	for _, target := range targets {
		if !target.urgent && held.Holds(target.id, target.owner, target.createdAt, target.session) {
			continue
		}
		recorded, err := c.store.StepMessageRecorded(target, reminderCutoff)
		if err != nil {
			continue
		}
		if recorded {
			future, err := c.store.StepMessageRecordedAt(target, futureCutoff, horizon)
			if err != nil || future {
				continue
			}
			target.pullForward = true
		} else {
			dueSessions[target.session] = true
			if target.isReminder {
				forceFlush[target.session] = true
			}
		}
		if target.ref.AfterMerge && target.ref.Step == protocol.StepVerify {
			var last int64
			if err := c.store.db.QueryRow(`SELECT MAX(last_notice_at,last_notice_due_at) FROM delivery_step_tasks WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=1`, target.id, target.revision, target.ref.Step, target.ref.For).Scan(&last); err != nil {
				continue
			}
			if last != 0 {
				target.noticeDue = VerifyReminderDue(time.Unix(target.createdAt, 0), time.Unix(0, last)).UnixNano()
			}
		}
		candidates[target.session] = append(candidates[target.session], target)
	}
	groups := map[string][]TaskTarget{}
	for session, ts := range candidates {
		if dueSessions[session] {
			groups[session] = ts
		}
	}
	ctx = context.WithValue(ctx, nudgeDueKey{}, dueSessions)
	c.checkStuckStepTasks(ctx, stuckLimit, dueSessions)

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
			c.dispatchNudge(ctx, m)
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
			c.dispatchNudge(ctx, m)
			c.logStepSent([]TaskTarget{t})
		}
	}
	for _, chunk := range immediateBatches {
		c.sendStepTaskBatch(ctx, chunk)
	}
	for session := range forceFlush {
		// A burst that already has a notice out stays in its quiet window.
		// Flushing it here would cut the same burst into two step-task
		// messages just because an unrelated nudge is due.
		// A batch that waits for a done notice stays too.
		if recentBySession[session] || c.awaitsHandback(session) {
			continue
		}
		c.FlushStepTasksArmedContext(ctx, session, 0)
	}
}

func (c *Coordinator) stepTaskTargets(leads string, candidateCutoff int64, change, session string) ([]TaskTarget, error) {
	// Who a caller's step is offered to depends on the task alone, and finding
	// it reads the live sessions. MATERIALIZED finds it once per task, not once
	// for each online session the task is compared with.
	holders := CallerHoldersSQL
	args := []any{leads}
	if change != "" {
		holders = strings.TrimSuffix(holders, ")") + ` WHERE t.change_id=?)`
		args = append(args, change)
	}
	query := `WITH ` + holders + `, offered AS MATERIALIZED (SELECT t.rowid AS task,` + CallerOfferedSession + ` AS session
		FROM delivery_step_tasks t CROSS JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
		JOIN holders h ON h.task=t.rowid WHERE t.claimed_by='' AND t.owner_node=?)
		SELECT t.change_id,t.revision,t.step,t.for_step,t.after_merge,t.owner_node,s.id,t.urgent,t.created_at,
		EXISTS(SELECT 1 FROM messages m WHERE m.id=` + SessionNoticeSQL + ` AND m.state<>'expired'),
		` + SessionNoticeSQL + ` IS NOT NULL
		FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
		JOIN sessions s ON s.online=1 AND s.worker=''
		WHERE ` + StepNotWaitingSQL + ` AND t.claimed_by='' AND c.state IN ('open','merged')
		AND ((t.owner_node='/merger' AND ` + mergerSessionSQL("s") + `) OR (t.owner_node=? AND s.id=(SELECT f.session FROM offered f WHERE f.task=t.rowid)) OR ` + sessionRepoSQL + `=t.owner_node OR
		 (t.owner_node=? AND EXISTS(SELECT 1 FROM json_each(t.delegates) a WHERE a.value=` + sessionRepoSQL + ` OR a.value='agent:'||COALESCE(s.agent_id,''))))
		AND s.harness NOT IN ('owner','bot','cto')
        AND ((t.step='verify' AND t.after_merge=1 AND ?<>0) OR NOT EXISTS (SELECT 1 FROM messages m
        WHERE m.id=` + SessionNoticeSQL + ` AND m.state<>'expired' AND (?=0 OR m.created_at>=?)))`
	args = append(args, callerTaskOwner, c.store.now().Unix(), callerTaskOwner, delegateTaskOwner, candidateCutoff, candidateCutoff, candidateCutoff)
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
		var isReminderInt int
		if err = rows.Scan(&target.id, &target.revision, &target.ref.Step, &target.ref.For, &after, &target.owner, &target.session, &urgentInt, &target.createdAt, &isReminderInt, &target.wasNotified); err != nil {
			break
		}
		target.ref.AfterMerge = after != 0
		target.urgent = urgentInt != 0
		target.isReminder = isReminderInt != 0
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

// nudgeDueKey carries the sessions a pass flushes for into its stuck check.
type nudgeDueKey struct{}

// stuckStepWhere is the WHERE of a stuck step task: ready and unclaimed, the
// change is in the phase that owns it, its caller exists, it waited past the
// cutoff, and no notice was sent for it yet. Both the due-session read and the
// notice pass use it, so neither repeats the rule.
const stuckStepWhere = `WHERE ` + StepNotWaitingSQL + ` AND t.claimed_by='' AND (t.step<>'verify' OR t.after_merge=0 OR t.stuck_notified=0)
 AND ((t.after_merge=0 AND c.state='open') OR (t.after_merge=1 AND c.state='merged'))
 AND c.caller<>'' AND t.created_at<=? AND EXISTS(SELECT 1 FROM sessions WHERE id=c.caller)
 AND NOT EXISTS(SELECT 1 FROM messages WHERE sender='agent-net' AND idem_key='delivery:stuck:' || t.change_id || ':' || t.revision || ':' || t.step || ':' || t.for_step || ':' || t.after_merge)`

// DueStuckSessions lists the sessions that a stuck step notice goes to: the
// holder, or the top session when no session holds it.
func (s *Store) DueStuckSessions(stuck time.Duration, snapshot ...string) (map[string]bool, error) {
	out := map[string]bool{}
	if stuck <= 0 {
		return out, nil
	}
	leads, err := CallerLeadsJSON(s.db, s.deps.MergerLeads, snapshot...)
	if err != nil {
		return nil, err
	}
	top, err := s.topSession()
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`WITH `+CallerHoldersSQL+` SELECT DISTINCT COALESCE(NULLIF(h.id,''),?) FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision JOIN holders h ON h.task=t.rowid
 `+stuckStepWhere, leads, top, s.now().Unix(), s.now().Add(-stuck).Unix())
	if err != nil {
		return nil, err
	}
	var stuckSessions []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			break
		}
		stuckSessions = append(stuckSessions, id)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		return nil, err
	}
	for _, id := range stuckSessions {
		out[id] = true
	}
	return out, nil
}

// CheckStuckStepTasks sends a notice to the caller session of any change whose
// ready delivery step has remained unclaimed past the stuck limit.
func (c *Coordinator) CheckStuckStepTasks(ctx context.Context, stuckLimit time.Duration) {
	dueSessions, _ := ctx.Value(nudgeDueKey{}).(map[string]bool)
	c.checkStuckStepTasks(ctx, stuckLimit, dueSessions)
}

// checkStuckStepTasks is CheckStuckStepTasks for a pass that already knows
// which sessions it flushes for.
func (c *Coordinator) checkStuckStepTasks(ctx context.Context, stuckLimit time.Duration, dueSessions map[string]bool) {
	if stuckLimit <= 0 {
		return
	}
	now := c.store.now()
	cutoff := now.Add(-stuckLimit).Unix()
	if dueSessions != nil {
		cutoff += int64(c.store.deps.NudgeLookahead / time.Second)
	}
	leads, err := CallerLeadsJSON(c.store.db, c.store.deps.MergerLeads, CallerLeadsFromContext(ctx)...)
	if err != nil {
		c.logLine("error", "where", "stuck step holders", "err", err)
		return
	}
	// A merger's step with no holder goes to the top, never back to the merger.
	top, err := c.store.topSession()
	if err != nil {
		c.logLine("error", "where", "stuck step top session", "err", err)
		return
	}
	rows, err := c.store.db.Query(`WITH `+CallerHoldersSQL+` SELECT t.change_id, t.revision, t.step, t.for_step, t.after_merge, t.owner_node, t.created_at, COALESCE(`+CallerLiveSession+`,NULLIF(h.id,''),?), h.id='', c.title
		FROM delivery_step_tasks t
		JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
		JOIN holders h ON h.task=t.rowid
		`+stuckStepWhere, leads, top, c.store.now().Unix(), cutoff)
	if err != nil {
		c.logLine("error", "where", "stuck step tasks query", "err", err)
		return
	}
	type stuckItem struct {
		changeID    string
		revision    int
		ref         protocol.StepRef
		owner       string
		createdAt   int64
		to          string
		noLead      bool
		changeTitle string
	}
	var items []stuckItem
	for rows.Next() {
		var it stuckItem
		var after int
		if err = rows.Scan(&it.changeID, &it.revision, &it.ref.Step, &it.ref.For, &after, &it.owner, &it.createdAt, &it.to, &it.noLead, &it.changeTitle); err != nil {
			break
		}
		it.ref.AfterMerge = after != 0
		items = append(items, it)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		c.logLine("error", "where", "stuck step tasks scan", "err", err)
		return
	}

	for _, it := range items {
		// No CTO yet: a later pass sends it.
		if it.to == "" {
			continue
		}
		if dueSessions != nil && !dueSessions[it.to] {
			continue
		}
		idemKey := fmt.Sprintf("delivery:stuck:%s:%d:%s:%s:%d", it.changeID, it.revision, it.ref.Step, it.ref.For, boolInt(it.ref.AfterMerge))
		age := now.Sub(time.Unix(it.createdAt, 0))
		ageStr := formatAge(age)
		displayOwner := taskDisplayOwner(it.owner)
		title := protocol.NeutralizeMarkers(it.changeTitle)
		prefix := title + " (" + it.changeID + "): "
		if title == "" {
			prefix = it.changeID + ": "
		}
		body := fmt.Sprintf("%s%s has waited %s for %s; nobody claimed it.",
			prefix, it.ref.String(), ageStr, displayOwner)
		if it.noLead {
			body = fmt.Sprintf("%s%s has waited %s. The merger that started this change has no project lead above it, so nobody can report the step. Name a lead for the project.",
				prefix, it.ref.String(), ageStr)
		}

		m := protocol.Message{
			ID:             protocol.NewID("m"),
			ConversationID: protocol.NewID("c"),
			From:           "agent-net",
			FromName:       "agent-net",
			FromHarness:    "agent-net",
			To:             it.to,
			Type:           protocol.TypeNotification,
			Body:           body,
			IdempotencyKey: idemKey,
			CreatedAt:      now.UTC(),
			ExpiresAt:      now.Add(protocol.DefaultTTL).UTC(),
			State:          protocol.StateStored,
		}

		tx, err := c.store.db.Begin()
		if err != nil {
			c.logLine("error", "where", "stuck step notice begin", "err", err)
			continue
		}
		res, err := tx.Exec(`INSERT OR IGNORE INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
			VALUES(?,?,?,?,?,?,?,0,?,?,?,?)`, m.ID, m.ConversationID, m.ParentID, m.From, m.To, m.Type, m.Body,
			m.IdempotencyKey, m.CreatedAt.UnixNano(), m.ExpiresAt.UnixNano(), m.State)
		if err != nil {
			tx.Rollback()
			c.logLine("error", "where", "stuck step notice insert", "err", err)
			continue
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			tx.Rollback()
			continue
		}
		if _, err := tx.Exec(`UPDATE delivery_step_tasks SET stuck_notified=1 WHERE step='verify' AND after_merge=1 AND change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=?`, it.changeID, it.revision, it.ref.Step, it.ref.For, boolInt(it.ref.AfterMerge)); err != nil {
			tx.Rollback()
			continue
		}
		if err := tx.Commit(); err != nil {
			c.logLine("error", "where", "stuck step notice commit", "err", err)
			continue
		}
		c.store.logMessage(m)
		c.dispatchNudge(ctx, m)
	}
}

// WakeOfflineStepOwners asks only the recorded merger or the change's caller
// to resume. Project and delegate owners can have many old sessions, so their
// tasks wait for an online session. No notice is created until discovery brings
// a session online, preserving batching across its accumulated ready tasks.
func (c *Coordinator) WakeOfflineStepOwners(ctx context.Context, reminderCutoff int64, snapshot ...string) {
	leads, err := CallerLeadsJSON(c.store.db, c.store.deps.MergerLeads, snapshot...)
	if err != nil {
		c.logLine("error", "where", "offline step holders", "err", err)
		return
	}
	// Each task names the one session to wake, so it is read by id. Joining on
	// online=0 paired every task with every offline session ever stored.
	rows, err := c.store.db.Query(`WITH `+CallerHoldersSQL+` SELECT DISTINCT s.id,
  `+SessionNoticeSQL+` IS NOT NULL,t.change_id,t.owner_node,t.created_at,t.urgent
  FROM delivery_step_tasks t CROSS JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
  JOIN holders h ON h.task=t.rowid CROSS JOIN sessions s ON s.id=CASE t.owner_node WHEN ? THEN (SELECT pm.merger_session FROM repos pm WHERE pm.id=c.project)
   ELSE h.id END
  WHERE `+StepNotWaitingSQL+` AND t.claimed_by=''
  AND s.online=0 AND s.harness IN ('claude','codex','opencode','agy') AND s.worker=''
  AND ((t.after_merge=0 AND c.state='open') OR (t.after_merge=1 AND c.state='merged'))
  AND (t.owner_node=? OR (t.owner_node=? AND NOT `+CallerHolderLive+`))
  AND NOT EXISTS (SELECT 1 FROM messages m
   WHERE m.id=`+SessionNoticeSQL+` AND m.state<>'expired' AND (?=0 OR m.created_at>=?))`, leads, mergerTaskOwner, c.store.now().Unix(), mergerTaskOwner, callerTaskOwner, reminderCutoff, reminderCutoff)
	if err != nil {
		c.logLine("error", "where", "offline step owners", "err", err)
		return
	}
	type wakeTarget struct {
		id       string
		reminder bool
	}
	type wakeRow struct {
		target  wakeTarget
		change  string
		owner   string
		created int64
		urgent  int
	}
	// The rows hold a read connection. held.Holds reads the change and the
	// project's pipeline on the same pool, so every row is read and the rows
	// closed before the first check: otherwise a one-connection pool waits
	// for the connection its own rows hold.
	var read []wakeRow
	for rows.Next() {
		var r wakeRow
		if err = rows.Scan(&r.target.id, &r.target.reminder, &r.change, &r.owner, &r.created, &r.urgent); err != nil {
			break
		}
		read = append(read, r)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		c.logLine("error", "where", "offline step owners", "err", err)
		return
	}
	held := c.store.CallerOnlyHold(reminderCutoff)
	var ids []wakeTarget
	for _, r := range read {
		// A caller that does its own steps is not woken for a step that has
		// not waited yet. An urgent task (handed back by a stopped merger) is not held.
		if r.urgent == 0 && held.Holds(r.change, r.owner, r.created, r.target.id) {
			continue
		}
		ids = append(ids, r.target)
	}
	seen := map[string]bool{}
	for _, target := range ids {
		if seen[target.id] {
			continue
		}
		seen[target.id] = true
		if c.deps.AgentStored == nil || c.deps.WakeSession == nil {
			continue
		}
		a, ok, err := c.deps.AgentStored(target.id)
		if err != nil {
			c.logLine("error", "where", "offline step owner", "err", err)
			continue
		}
		if ok {
			c.deps.WakeSession(ctx, a)
		}
	}
}

// formatAge writes a duration in the compact form the notices use.
func formatAge(d time.Duration) string {
	d = d.Round(time.Second)
	if d <= 0 {
		return "0s"
	}
	if d >= time.Hour {
		h := int(d / time.Hour)
		m := int((d % time.Hour) / time.Minute)
		s := int((d % time.Minute) / time.Second)
		if m == 0 && s == 0 {
			return fmt.Sprintf("%dh", h)
		}
		if s == 0 {
			return fmt.Sprintf("%dh%dm", h, m)
		}
		return fmt.Sprintf("%dh%dm%ds", h, m, s)
	}
	if d >= time.Minute {
		m := int(d / time.Minute)
		s := int((d % time.Minute) / time.Second)
		if s == 0 {
			return fmt.Sprintf("%dm", m)
		}
		return fmt.Sprintf("%dm%ds", m, s)
	}
	return fmt.Sprintf("%ds", int(d/time.Second))
}
