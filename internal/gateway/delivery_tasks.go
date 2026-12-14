package gateway

import (
	"context"
	"fmt"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

type nodeTaskTarget struct {
	id, owner, session string
	revision           int
	ref                protocol.StepRef
	urgent             bool
	createdAt          int64
	isReminder         bool
	wasNotified        bool // Includes expired notices; a pause must not reclassify these as first notices.
	pullForward        bool
	noticeDue          int64
}

// runHasTest says whether a handed-out run includes the test step before
// merge, whose task carries the test history and machine facts.
func runHasTest(run []protocol.StepRef) bool {
	for _, ref := range run {
		if ref.Step == protocol.StepTest && !ref.AfterMerge {
			return true
		}
	}
	return false
}

func taskDisplayOwner(owner string) string {
	switch owner {
	case callerTaskOwner:
		return "caller"
	case mergerTaskOwner:
		return "merger"
	case delegateTaskOwner:
		return "delegate"
	default:
		return owner
	}
}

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

const defaultStepTaskQuietWindow = 10 * time.Second
const defaultStepTaskRecentWindow = 30 * time.Second
const defaultStepTaskBatchCap = 25

type handbackCallerKey struct{}

type stepTaskBatch struct {
	session string
	targets []nodeTaskTarget
	timer   *time.Timer
	// timerGen names the quiet-window timer that is armed now. A timer that
	// had already fired when a newer task re-armed it still runs its callback;
	// the callback sees an old generation and does nothing, so a task that
	// just joined the batch waits a full quiet window.
	timerGen uint64
}

func (g *Gateway) quietWindow() time.Duration {
	if g.stepTaskQuietWindow > 0 {
		return g.stepTaskQuietWindow
	}
	if g.opts.StepTaskQuietWindow > 0 {
		return g.opts.StepTaskQuietWindow
	}
	return defaultStepTaskQuietWindow
}

func (g *Gateway) recentWindow() time.Duration {
	if g.stepTaskRecentWindow > 0 {
		return g.stepTaskRecentWindow
	}
	if g.opts.StepTaskRecentWindow > 0 {
		return g.opts.StepTaskRecentWindow
	}
	return defaultStepTaskRecentWindow
}

func (g *Gateway) batchCap() int {
	if g.stepTaskBatchCap > 0 {
		return g.stepTaskBatchCap
	}
	if g.opts.StepTaskBatchCap > 0 {
		return g.opts.StepTaskBatchCap
	}
	return defaultStepTaskBatchCap
}

func (g *Gateway) recordSessionReport(sessionID string) {
	if sessionID == "" {
		return
	}
	g.lastReportMu.Lock()
	if g.lastReportBySession == nil {
		g.lastReportBySession = make(map[string]time.Time)
	}
	g.lastReportBySession[sessionID] = time.Now()
	g.lastReportMu.Unlock()
}

func targetInBatch(list []nodeTaskTarget, t nodeTaskTarget) bool {
	for _, x := range list {
		if x.id == t.id && x.revision == t.revision && x.ref == t.ref && x.session == t.session {
			return true
		}
	}
	return false
}

func (g *Gateway) flushStepTasks(session string) {
	g.flushStepTasksArmed(session, 0)
}

// flushStepTasksArmed is flushStepTasks for a quiet-window timer. It sends
// the batch only while that timer is the one armed on it (gen 0 sends
// always). A timer that fired just before a new task re-armed the batch is
// stale: sending then would cut the burst in two.
func (g *Gateway) flushStepTasksArmed(session string, gen uint64) {
	g.flushStepTasksArmedContext(context.Background(), session, gen)
}

func (g *Gateway) flushStepTasksArmedContext(ctx context.Context, session string, gen uint64) {
	g.stepBatchesMu.Lock()
	if g.stepBatches == nil {
		g.stepBatchesMu.Unlock()
		return
	}
	b, ok := g.stepBatches[session]
	if ok && gen != 0 && b.timerGen != gen {
		g.stepBatchesMu.Unlock()
		return
	}
	if !ok || len(b.targets) == 0 {
		delete(g.stepBatches, session)
		g.stepBatchesMu.Unlock()
		return
	}
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	toSend := b.targets
	delete(g.stepBatches, session)
	g.stepBatchesMu.Unlock()

	if g.onStepBatchFlushed != nil {
		g.onStepBatchFlushed(session)
	}
	g.sendStepTaskBatch(ctx, toSend)
}

func (g *Gateway) flushStepTaskBatches() {
	g.stepBatchesMu.Lock()
	if g.stepBatches == nil {
		g.stepBatchesMu.Unlock()
		return
	}
	var sessions []string
	for s := range g.stepBatches {
		sessions = append(sessions, s)
	}
	g.stepBatchesMu.Unlock()

	for _, s := range sessions {
		g.flushStepTasks(s)
	}
}

func (g *Gateway) sendStepTaskBatch(ctx context.Context, targets []nodeTaskTarget) {
	if len(targets) == 0 {
		return
	}
	cap := g.batchCap()
	for len(targets) > 0 {
		n := len(targets)
		if n > cap {
			n = cap
		}
		chunk := targets[:n]
		targets = targets[n:]
		m, err := g.store.storeStepTaskMessagesInternal(chunk, true)
		if err != nil {
			g.logLine("error", "where", "step task message", "err", err)
			continue
		}
		if m.ID != "" {
			g.dispatchNudge(ctx, m)
			g.logStepSent(chunk)
		}
	}
}

// logStepSent logs that the gateway sent step work by itself.
func (g *Gateway) logStepSent(targets []nodeTaskTarget) {
	if len(targets) == 0 {
		return
	}
	if len(targets) == 1 {
		g.logLine("delivery.step_dispatched", "change", targets[0].id, "step", targets[0].ref.String())
		return
	}
	g.logLine("delivery.step_dispatched", "count", len(targets))
}

// dispatchStepTasks writes system notifications per eligible session.
// Tasks are coalesced into batches per recipient when the session has recent activity
// or reported the step before it.
func (g *Gateway) dispatchStepTasks(ctx context.Context) {
	g.nudgeMu.Lock()
	defer g.nudgeMu.Unlock()
	batch := &nudgeCollection{}
	if seed, ok := ctx.Value(nudgeSeedKey{}).(protocol.Message); ok {
		batch.messages = append(batch.messages, seed)
	}
	ctx = context.WithValue(ctx, nudgeCollectionKey{}, batch)
	defer g.flushNudges(ctx, batch)

	g.stepDispatchRuns.Add(1)
	defer g.startLoop("dispatchStepTasks")()
	// End tasks the change's state has already made unreportable before
	// choosing what to hand out; their notices must not become reminders.
	if err := g.store.retireObsoleteStepTasks(); err != nil {
		g.logLine("error", "where", "retire obsolete step tasks", "err", err)
	}
	snap, err := g.store.SettingsSnapshot()
	stuckLimit := 12 * time.Hour
	if err == nil {
		stuckLimit = snap.Duration("delivery.step_stuck", settings.Where{})
	}
	reminderCutoff := g.store.stepReminderCutoff()

	leads, err := callerLeadsJSON(g.store.db)
	if err != nil {
		g.logLine("error", "where", "caller leads", "err", err)
		return
	}
	ctx = context.WithValue(ctx, callerLeadsKey{}, leads)
	g.wakeOfflineStepOwners(ctx, reminderCutoff, leads)
	g.escalateCallerSteps(ctx, stuckLimit)
	g.syncWaitingWorkAsks(leads)
	candidateCutoff := reminderCutoff
	if candidateCutoff != 0 {
		candidateCutoff += int64(nudgeLookahead)
	}
	// Who a caller's step is offered to depends on the task alone, and finding
	// it reads the live sessions. MATERIALIZED finds it once per task, not once
	// for each online session the task is compared with.
	rows, err := g.store.db.Query(`WITH `+callerHoldersSQL+`, offered AS MATERIALIZED (SELECT t.rowid AS task,`+callerOfferedSession+` AS session
		FROM delivery_step_tasks t CROSS JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
		JOIN holders h ON h.task=t.rowid WHERE t.claimed_by='' AND t.owner_node=?)
		SELECT t.change_id,t.revision,t.step,t.for_step,t.after_merge,t.owner_node,s.id,t.urgent,t.created_at,
		EXISTS(SELECT 1 FROM messages m WHERE m.id=`+sessionNoticeSQL+` AND m.state<>'expired'),
		`+sessionNoticeSQL+` IS NOT NULL
		FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
		JOIN sessions s ON s.online=1 AND s.worker=''
		WHERE `+stepNotWaitingSQL+` AND t.claimed_by='' AND c.state IN ('open','merged')
		AND ((t.owner_node='/merger' AND `+mergerSessionSQL("s")+`) OR (t.owner_node=? AND s.id=(SELECT f.session FROM offered f WHERE f.task=t.rowid)) OR `+sessionRepoSQL+`=t.owner_node OR
		 (t.owner_node=? AND EXISTS(SELECT 1 FROM json_each(t.delegates) a WHERE a.value=`+sessionRepoSQL+` OR a.value='agent:'||COALESCE(s.agent_id,''))))
		AND s.harness NOT IN ('owner','bot','cto')
        AND ((t.step='verify' AND t.after_merge=1 AND ?<>0) OR NOT EXISTS (SELECT 1 FROM messages m
        WHERE m.id=`+sessionNoticeSQL+` AND m.state<>'expired' AND (?=0 OR m.created_at>=?)))`, leads, callerTaskOwner, g.store.now().Unix(), callerTaskOwner, delegateTaskOwner, candidateCutoff, candidateCutoff, candidateCutoff)
	if err != nil {
		g.logLine("error", "where", "step task targets", "err", err)
		return
	}
	var targets []nodeTaskTarget
	for rows.Next() {
		var target nodeTaskTarget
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
		g.logLine("error", "where", "step task targets", "err", err)
		return
	}

	dueSessions, err := g.store.dueNudgeSessions(stuckLimit, leads)
	if err != nil {
		g.logLine("error", "where", "nudge due sessions", "err", err)
		return
	}
	forceFlush := map[string]bool{}
	for session := range dueSessions {
		forceFlush[session] = true
	}
	for _, m := range batch.messages {
		forceFlush[m.To] = true
		dueSessions[m.To] = true
	}
	held := g.store.callerOnlyHold(reminderCutoff)
	candidates := map[string][]nodeTaskTarget{}
	horizon := g.store.now().Add(nudgeLookahead)
	futureCutoff := reminderCutoff
	if futureCutoff != 0 {
		futureCutoff += int64(nudgeLookahead)
	}
	for _, target := range targets {
		if !target.urgent && held.holds(target.id, target.owner, target.createdAt, target.session) {
			continue
		}
		recorded, err := g.store.stepMessageRecorded(target, reminderCutoff)
		if err != nil {
			continue
		}
		if recorded {
			future, err := g.store.stepMessageRecordedAt(target, futureCutoff, horizon)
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
			if err := g.store.db.QueryRow(`SELECT MAX(last_notice_at,last_notice_due_at) FROM delivery_step_tasks WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=1`, target.id, target.revision, target.ref.Step, target.ref.For).Scan(&last); err != nil {
				continue
			}
			if last != 0 {
				target.noticeDue = verifyReminderDue(time.Unix(target.createdAt, 0), time.Unix(0, last)).UnixNano()
			}
		}
		candidates[target.session] = append(candidates[target.session], target)
	}
	groups := map[string][]nodeTaskTarget{}
	for session, ts := range candidates {
		if dueSessions[session] {
			groups[session] = ts
		}
	}
	ctx = context.WithValue(ctx, nudgeDueKey{}, dueSessions)
	g.checkStuckStepTasks(ctx, stuckLimit)
	reminders, err := g.store.remindPendingBefore(horizon, dueSessions)
	if err != nil {
		g.logLine("error", "where", "pending reminders", "err", err)
	}
	for _, m := range reminders {
		g.dispatchNudge(ctx, m)
	}

	recentBySession := map[string]bool{}
	for session := range groups {
		recent, _ := g.store.sessionHasRecentStepMessage(session, g.recentWindow())
		recentBySession[session] = recent
	}

	cap := g.batchCap()
	quiet := g.quietWindow()

	var urgentTargets []nodeTaskTarget
	var immediateSingle []nodeTaskTarget
	var immediateBatches [][]nodeTaskTarget
	var timerSchedules []string

	g.stepBatchesMu.Lock()
	if g.stepBatches == nil {
		g.stepBatches = make(map[string]*stepTaskBatch)
	}

	for session, group := range groups {
		var batchable []nodeTaskTarget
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
		b, hasBatch := g.stepBatches[session]

		// A hand-back's caller task can join its done notice in this same
		// quiet window. The timer still sends the task if no notice follows.
		deferredCaller, _ := ctx.Value(handbackCallerKey{}).(string)
		if session != deferredCaller && !recent && (!hasBatch || len(b.targets) == 0) {
			if len(batchable) == 1 {
				immediateSingle = append(immediateSingle, batchable[0])
			} else {
				immediateBatches = append(immediateBatches, batchable)
			}
			continue
		}

		if !hasBatch {
			b = &stepTaskBatch{session: session}
			g.stepBatches[session] = b
		}
		for _, t := range batchable {
			if !targetInBatch(b.targets, t) {
				b.targets = append(b.targets, t)
			}
		}
		for len(b.targets) >= cap {
			chunk := b.targets[:cap]
			b.targets = b.targets[cap:]
			immediateBatches = append(immediateBatches, chunk)
		}
		if len(b.targets) == 0 {
			if b.timer != nil {
				b.timer.Stop()
				b.timer = nil
			}
			delete(g.stepBatches, session)
		} else {
			timerSchedules = append(timerSchedules, session)
		}
	}

	for _, session := range timerSchedules {
		b := g.stepBatches[session]
		if b != nil {
			sess := session
			if b.timer != nil {
				b.timer.Stop()
			}
			g.stepBatchGen++
			gen := g.stepBatchGen
			b.timerGen = gen
			b.timer = time.AfterFunc(quiet, func() {
				g.flushStepTasksArmed(sess, gen)
			})
		}
	}
	g.stepBatchesMu.Unlock()

	for _, t := range urgentTargets {
		m, err := g.store.storeStepTaskMessagesInternal([]nodeTaskTarget{t}, false)
		if err != nil {
			g.logLine("error", "where", "step task message", "err", err)
			continue
		}
		_ = g.store.clearTaskUrgent(t)
		if m.ID != "" {
			g.dispatchNudge(ctx, m)
			g.logStepSent([]nodeTaskTarget{t})
		}
	}
	for _, t := range immediateSingle {
		m, err := g.store.storeStepTaskMessagesInternal([]nodeTaskTarget{t}, false)
		if err != nil {
			g.logLine("error", "where", "step task message", "err", err)
			continue
		}
		if m.ID != "" {
			g.dispatchNudge(ctx, m)
			g.logStepSent([]nodeTaskTarget{t})
		}
	}
	for _, batch := range immediateBatches {
		g.sendStepTaskBatch(ctx, batch)
	}
	for session := range forceFlush {
		// A burst that already has a notice out stays in its quiet window.
		// Flushing it here would cut the same burst into two step-task
		// messages just because an unrelated nudge is due.
		if recentBySession[session] {
			continue
		}
		g.flushStepTasksArmedContext(ctx, session, 0)
	}
}

// checkStuckStepTasks sends a notice to the caller session of any change whose
// ready delivery step has remained unclaimed past the stuck limit.
func (g *Gateway) checkStuckStepTasks(ctx context.Context, stuckLimit time.Duration) {
	if stuckLimit <= 0 {
		return
	}
	now := g.store.now()
	cutoff := now.Add(-stuckLimit).Unix()
	dueSessions, _ := ctx.Value(nudgeDueKey{}).(map[string]bool)
	if dueSessions != nil {
		cutoff += int64(nudgeLookahead / time.Second)
	}
	leads, err := callerLeadsJSON(g.store.db, callerLeadsFromContext(ctx)...)
	if err != nil {
		g.logLine("error", "where", "stuck step holders", "err", err)
		return
	}
	// A merger's step with no holder goes to the top, never back to the merger.
	top, err := ctoSessionQ(g.store.db)
	if err != nil {
		g.logLine("error", "where", "stuck step top session", "err", err)
		return
	}
	rows, err := g.store.db.Query(`WITH `+callerHoldersSQL+` SELECT t.change_id, t.revision, t.step, t.for_step, t.after_merge, t.owner_node, t.created_at, COALESCE(`+callerLiveSession+`,NULLIF(h.id,''),?), h.id='', c.title
		FROM delivery_step_tasks t
		JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
		JOIN holders h ON h.task=t.rowid
		WHERE `+stepNotWaitingSQL+` AND t.claimed_by='' AND (t.step<>'verify' OR t.after_merge=0 OR t.stuck_notified=0)
		AND ((t.after_merge=0 AND c.state='open') OR (t.after_merge=1 AND c.state='merged'))
		AND c.caller <> ''
		AND t.created_at <= ?
		AND EXISTS (SELECT 1 FROM sessions WHERE id=c.caller)
		AND NOT EXISTS (
			SELECT 1 FROM messages WHERE sender='agent-net' AND idem_key='delivery:stuck:' || t.change_id || ':' || t.revision || ':' || t.step || ':' || t.for_step || ':' || t.after_merge
		)`, leads, top, g.store.now().Unix(), cutoff)
	if err != nil {
		g.logLine("error", "where", "stuck step tasks query", "err", err)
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
		if err := rows.Scan(&it.changeID, &it.revision, &it.ref.Step, &it.ref.For, &after, &it.owner, &it.createdAt, &it.to, &it.noLead, &it.changeTitle); err != nil {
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
		g.logLine("error", "where", "stuck step tasks scan", "err", err)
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

		tx, err := g.store.db.Begin()
		if err != nil {
			g.logLine("error", "where", "stuck step notice begin", "err", err)
			continue
		}
		res, err := tx.Exec(`INSERT OR IGNORE INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
			VALUES(?,?,?,?,?,?,?,0,?,?,?,?)`, m.ID, m.ConversationID, m.ParentID, m.From, m.To, m.Type, m.Body,
			m.IdempotencyKey, m.CreatedAt.UnixNano(), m.ExpiresAt.UnixNano(), m.State)
		if err != nil {
			tx.Rollback()
			g.logLine("error", "where", "stuck step notice insert", "err", err)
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
			g.logLine("error", "where", "stuck step notice commit", "err", err)
			continue
		}
		g.store.logMessage(m)
		g.dispatchNudge(ctx, m)
	}
}

// wakeOfflineStepOwners asks only the recorded merger or the change's caller
// to resume. Project and delegate owners can have many old sessions, so their
// tasks wait for an online session. No notice is created until discovery brings
// a session online, preserving batching across its accumulated ready tasks.
func (g *Gateway) wakeOfflineStepOwners(ctx context.Context, reminderCutoff int64, snapshot ...string) {
	leads, err := callerLeadsJSON(g.store.db, snapshot...)
	if err != nil {
		g.logLine("error", "where", "offline step holders", "err", err)
		return
	}
	// Each task names the one session to wake, so it is read by id. Joining on
	// online=0 paired every task with every offline session ever stored.
	rows, err := g.store.db.Query(`WITH `+callerHoldersSQL+` SELECT DISTINCT s.id,
  `+sessionNoticeSQL+` IS NOT NULL,t.change_id,t.owner_node,t.created_at,t.urgent
  FROM delivery_step_tasks t CROSS JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
  JOIN holders h ON h.task=t.rowid CROSS JOIN sessions s ON s.id=CASE t.owner_node WHEN ? THEN (SELECT pm.merger_session FROM repos pm WHERE pm.id=c.project)
   ELSE h.id END
  WHERE `+stepNotWaitingSQL+` AND t.claimed_by=''
  AND s.online=0 AND s.harness IN ('claude','codex','opencode','agy') AND s.worker=''
  AND ((t.after_merge=0 AND c.state='open') OR (t.after_merge=1 AND c.state='merged'))
  AND (t.owner_node=? OR (t.owner_node=? AND NOT `+callerHolderLive+`))
  AND NOT EXISTS (SELECT 1 FROM messages m
   WHERE m.id=`+sessionNoticeSQL+` AND m.state<>'expired' AND (?=0 OR m.created_at>=?))`, leads, mergerTaskOwner, g.store.now().Unix(), mergerTaskOwner, callerTaskOwner, reminderCutoff, reminderCutoff)
	if err != nil {
		g.logLine("error", "where", "offline step owners", "err", err)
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
	// The rows hold a read connection. held.holds reads the change and the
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
		g.logLine("error", "where", "offline step owners", "err", err)
		return
	}
	held := g.store.callerOnlyHold(reminderCutoff)
	var ids []wakeTarget
	for _, r := range read {
		// A caller that does its own steps is not woken for a step that has
		// not waited yet. An urgent task (handed back by a stopped merger) is not held.
		if r.urgent == 0 && held.holds(r.change, r.owner, r.created, r.target.id) {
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
		a, ok, err := g.store.agentStored(target.id)
		if err != nil {
			g.logLine("error", "where", "offline step owner", "err", err)
			continue
		}
		if ok {
			g.wakeSession(ctx, a)
		}
	}
}
