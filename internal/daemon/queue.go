package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The queue (decision 0018). A start that finds no room waits here, first come
// first served per machine. The daemon looks at the queue every
// protocol.WorkerQueueTick and starts the head when it fits. The queue is in
// daemon.db, so a restart keeps it.

// admitOrQueue lets a start through, or queues it. It returns nil when the
// start may go on now (the start time is reserved), else the answer to give.
func (d *Daemon) admitOrQueue(l protocol.WorkerLaunch) *protocol.WorkerLaunched {
	d.qmu.Lock()
	defer d.qmu.Unlock()
	ahead, err := d.st.queueLen()
	if err != nil {
		ahead = 0
	}
	dec := d.admission(l.Harness, l.Model)
	if ahead == 0 && dec.OK {
		d.lastStart = time.Now()
		d.reserveWorkerBaseLocked(l.Base)
		return nil
	}
	why := dec.Reason
	if dec.OK {
		why = fmt.Sprintf("%d start(s) are waiting ahead of it", ahead)
	}
	if l.NoQueue {
		return &protocol.WorkerLaunched{NoRoom: true, Reason: why}
	}
	q := queuedFromLaunch(l, queueIDFor(l))
	if err := d.st.addQueued(q); err != nil {
		return &protocol.WorkerLaunched{Reason: "cannot queue: " + err.Error()}
	}
	reason := fmt.Sprintf("queued #%d on %s: %s", ahead+1, d.hostName(), why)
	d.Logf("worker.queued queue=%s position=%d project=%s harness=%s owner=%s room=%s reason=%q",
		q.ID, ahead+1, l.Project, l.Harness, l.Owner, dec.Room, why)
	return &protocol.WorkerLaunched{Queued: true, QueueID: q.ID, Position: ahead + 1, Reason: reason}
}

// queuedFromLaunch is the queue entry of a launch frame, under the start
// reference id.
func queuedFromLaunch(l protocol.WorkerLaunch, id string) queuedStart {
	return queuedStart{ID: id, Owner: l.Owner, OwnerName: l.OwnerName, Project: l.Project, Path: l.Path, Harness: l.Harness,
		Model: l.Model, Task: l.Task, Title: l.Title, Isolation: l.Isolation, Base: l.Base, RecordTask: l.RecordTask, Permissions: l.Permissions,
		DifficultyAsked: l.DifficultyAsked, DifficultyUsed: l.DifficultyUsed, Touches: strings.Join(l.Touches, ","), FromCTO: l.FromCTO, QueuedAt: time.Now(),
		Assessment: l.Assessment, AutoContinue: protocol.AutoContinueEnabled(l.AutoContinue), TaskID: l.TaskID, ContinuationPartial: l.ContinuationPartial, ChangeID: l.ChangeID, MCPServers: l.MCPServers, Fixes: l.Fixes,
		Why: l.Why, NotFamily: l.NotFamily, Automatic: l.Automatic}
}

// admitOrQueueResume lets a resume through, or queues it. It returns nil, nil
// when the resume may go on now (the start time is reserved), else the answer
// to give (with Queued=true).
func (d *Daemon) admitOrQueueResume(row *workerRow) (*protocol.WorkerResumeResult, error) {
	d.qmu.Lock()
	defer d.qmu.Unlock()
	ahead, err := d.st.queueLen()
	if err != nil {
		ahead = 0
	}
	dec := d.admission(row.Harness, row.Model)
	if ahead == 0 && dec.OK {
		d.lastStart = time.Now()
		d.reserveWorkerBaseLocked(row.Base)
		return nil, nil
	}
	q := queuedStart{
		ID:              protocol.NewID("q"),
		ResumeSession:   row.SessionID,
		Owner:           row.Owner,
		OwnerName:       row.OwnerName,
		Project:         row.Project,
		Path:            row.Path,
		Harness:         row.Harness,
		Model:           row.Model,
		Title:           row.Title,
		Base:            row.Base,
		Permissions:     row.Permissions,
		DifficultyAsked: row.DifficultyAsked,
		DifficultyUsed:  row.DifficultyUsed,
		Touches:         row.Touches,
		QueuedAt:        time.Now(),
		Assessment:      nil,
		AutoContinue:    row.AutoContinue,
		TaskID:          row.TaskID,
		ChangeID:        row.ChangeID,
		Fixes:           row.Fixes,
	}
	if err := d.st.addQueued(q); err != nil {
		return nil, fmt.Errorf("cannot queue: %w", err)
	}
	why := dec.Reason
	if dec.OK {
		why = fmt.Sprintf("%d start(s) are waiting ahead of it", ahead)
	}
	reason := fmt.Sprintf("queued #%d on %s: %s", ahead+1, d.hostName(), why)
	d.Logf("worker.queued queue=%s session=%s position=%d project=%s harness=%s owner=%s room=%s reason=%q",
		q.ID, row.SessionID, ahead+1, row.Project, row.Harness, row.Owner, dec.Room, why)
	return &protocol.WorkerResumeResult{Queued: true, QueueID: q.ID, Position: ahead + 1, Reason: reason}, nil
}

// queueIDFor is the queue ID of a start: the reference the gateway tracks it
// under, when it gave one, so a report of the start names what the gateway has.
func queueIDFor(l protocol.WorkerLaunch) string {
	if protocol.IsQueueID(l.StartRef) {
		return l.StartRef
	}
	return protocol.NewID("q")
}

// queueLoop checks the queue on a timer.
func (d *Daemon) queueLoop(ctx context.Context) {
	t := time.NewTicker(d.workerSettings("").QueueTick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if d.Connected() {
				// On its own, so a slow gateway does not hold up the queue.
				d.wg.Add(1)
				go func() { defer d.wg.Done(); d.flushStartOutcomes(ctx) }()
			}
			d.processQueue(ctx)
		}
	}
}

// stopInterruptedStartNote is the reason the caller gets when a daemon stop
// interrupts a start that had left the queue. The harness error such a stop
// causes, like a plugin that did not load or stopped at a step, or a live model lookup that
// failed, would read as a broken install. This says only what happened.
const stopInterruptedStartNote = "a daemon restart interrupted this start while it was launching, so the worker did not run. Start it again when the machine is back"

// processQueue ends the starts that waited too long or lost their owner, then
// starts the head of the queue if it fits.
func (d *Daemon) processQueue(ctx context.Context) {
	// A stop that has begun leaves the queue for the next daemon. A start it
	// took on its way out could not be looked after, and its launch failure
	// would read as a broken harness install.
	if d.stopping() {
		return
	}
	snap := d.SettingsSnapshot()
	entries, err := d.st.queue()
	if err != nil || len(entries) == 0 {
		return
	}
	now := time.Now()
	var live []queuedStart
	for _, e := range entries {
		set := d.workerSettingsWith(snap, e.Project)
		if e.ResumeSession != "" {
			row, ok, err := d.st.workerBySession(e.ResumeSession)
			if !ok || err != nil || row.EndedReason != protocol.StopHandback || !row.Resumable || checkWorkerWorktree(&row) != nil || (row.Worktree == "" && row.StartedAt.Add(set.MaxAge).Before(now)) {
				d.qmu.Lock()
				gone := !d.st.removeQueued(e.ID)
				d.qmu.Unlock()
				if gone {
					continue
				}
				d.Logf("worker.queue_dropped queue=%s session=%s project=%s harness=%s owner=%s reason=%q",
					e.ID, e.ResumeSession, e.Project, e.Harness, e.Owner, "the worker's restart window ended")
				d.notStarted(ctx, e, fmt.Sprintf("worker %s is no longer waiting to be started again", e.ResumeSession))
				continue
			}
		}
		if now.Sub(e.QueuedAt) >= set.QueueTimeout {
			d.qmu.Lock()
			dec := d.admission(e.Harness, e.Model)
			gone := !d.st.removeQueued(e.ID)
			d.qmu.Unlock()
			if gone {
				continue
			}
			why := fmt.Sprintf("it waited %s in the queue and the machine still had no room", set.QueueTimeout)
			if dec.Reason != "" {
				why += " (" + dec.Reason + ")"
			}
			d.Logf("worker.not_started queue=%s project=%s harness=%s owner=%s reason=%q", e.ID, e.Project, e.Harness, e.Owner, why)
			d.notStarted(ctx, e, why)
			continue
		}
		live = append(live, e)
	}
	if !d.Connected() {
		return
	}
	// The caller left: drop its starts, as a running worker ends when its
	// owner is gone.
	kept := live[:0]
	var dropped []queuedStart
	checked := map[string]bool{} // owner -> offline
	for _, e := range live {
		set := d.workerSettingsWith(snap, e.Project)
		off, seen := checked[e.Owner]
		if !seen {
			off = d.ownerOffline(ctx, e.Owner)
			checked[e.Owner] = off
		}
		d.qmu.Lock()
		if !off {
			delete(d.qGone, e.ID)
		} else if d.qGone[e.ID].IsZero() {
			d.qGone[e.ID] = now
		}
		leave := !d.qGone[e.ID].IsZero() && now.Sub(d.qGone[e.ID]) >= set.OwnerGrace
		if leave && d.st.removeQueued(e.ID) {
			delete(d.qGone, e.ID)
			d.Logf("worker.queue_dropped queue=%s project=%s owner=%s reason=%q", e.ID, e.Project, e.Owner, "its owner ended or stayed offline")
			dropped = append(dropped, e)
		}
		d.qmu.Unlock()
		if !leave {
			kept = append(kept, e)
		}
	}
	// The gateway tracks each start until it hears how it ended.
	for _, e := range dropped {
		d.notStarted(ctx, e, "its owner ended or stayed offline while the start waited in the queue")
	}
	if len(kept) == 0 {
		return
	}
	head := kept[0]
	if !d.takeQueuedHead(head) {
		return
	}
	d.startQueued(ctx, head)
}

// takeQueuedHead removes a start from the queue when it may go now, and
// reserves its branch and start time. It takes nothing once Stop has begun:
// that start stays queued for the next daemon.
func (d *Daemon) takeQueuedHead(head queuedStart) bool {
	d.qmu.Lock()
	defer d.qmu.Unlock()
	if d.stopping() {
		return false
	}
	if dec := d.admission(head.Harness, head.Model); !dec.OK || !d.st.removeQueued(head.ID) {
		return false
	}
	d.lastStart = time.Now()
	d.reserveWorkerBaseLocked(head.Base)
	delete(d.qGone, head.ID)
	return true
}

// startQueued starts the worker for a queue entry that has room. The owner's
// machine sends the task; this machine tells the owner it started.
func (d *Daemon) startQueued(ctx context.Context, e queuedStart) {
	if d.stopping() {
		// The stop began after the head left the queue but before anything
		// launched. Put it back, in its place, for the next daemon.
		if err := d.st.putQueuedBack(e); err != nil {
			d.clearStartReservation()
			d.Logf("worker.not_started queue=%s project=%s harness=%s owner=%s reason=%q", e.ID, e.Project, e.Harness, e.Owner, err.Error())
			d.notStarted(ctx, e, "the daemon stopped before the start began, and it could not be put back in the queue: "+err.Error())
			return
		}
		d.clearStartReservation()
		d.Logf("worker.requeued queue=%s project=%s harness=%s owner=%s reason=%q", e.ID, e.Project, e.Harness, e.Owner, "the daemon stopped before the start began")
		return
	}
	if e.ResumeSession != "" {
		d.startQueuedResume(ctx, e)
		return
	}
	// If the daemon stops during the launch, the caller still hears of it.
	d.holdQueuedStart(e)
	if e.Automatic {
		// The reading that chose this model may be old. The start asks the
		// gate again before it leaves the queue (decision 0162).
		if answer, ok := d.recheckQueued(ctx, &e); ok {
			if refused := applyRecheck(&e, answer); refused != "" {
				d.clearStartReservation()
				d.Logf("worker.not_started queue=%s project=%s harness=%s owner=%s reason=%q", e.ID, e.Project, e.Harness, e.Owner, refused)
				d.notStarted(ctx, e, "the gate refused the start when it left the queue: "+refused)
				return
			}
		}
	}
	l := protocol.WorkerLaunch{StartRef: e.ID, Project: e.Project, Path: e.Path, Harness: e.Harness, Model: e.Model, Owner: e.Owner, OwnerName: e.OwnerName,
		Task: e.Task, Title: e.Title, Isolation: e.Isolation, Base: e.Base, RecordTask: e.RecordTask, Permissions: e.Permissions,
		DifficultyAsked: e.DifficultyAsked, DifficultyUsed: e.DifficultyUsed, Touches: splitTouches(e.Touches), Assessment: e.Assessment,
		AutoContinue: &e.AutoContinue, TaskID: e.TaskID, ContinuationPartial: e.ContinuationPartial, ChangeID: e.ChangeID, MCPServers: e.MCPServers, Fixes: e.Fixes,
		Why: e.Why, NotFamily: e.NotFamily, Automatic: e.Automatic}
	out, err := d.runWorkerStart(ctx, l)
	if err != nil {
		d.clearStartReservation()
		if d.stopping() {
			// The stop canceled the launch, so the harness error it caused
			// (a plugin that "did not load" or "stopped at" a step, a live model lookup that
			// failed) is not a reason to reinstall anything.
			d.Logf("worker.not_started queue=%s project=%s harness=%s owner=%s reason=%q", e.ID, e.Project, e.Harness, e.Owner, stopInterruptedStartNote)
			d.notStarted(ctx, e, stopInterruptedStartNote)
			return
		}
		d.Logf("worker.not_started queue=%s project=%s harness=%s owner=%s reason=%q", e.ID, e.Project, e.Harness, e.Owner, err.Error())
		d.notStarted(ctx, e, "the machine had room, but the start failed: "+err.Error())
		return
	}
	// The worker exists now: its own end tells the caller from here on.
	d.st.dropStartOutcome(notStartedOutcomeKey(e.ID))
	waited := time.Since(e.QueuedAt)
	d.Logf("worker.dequeued queue=%s session=%s project=%s harness=%s owner=%s waited=%s", e.ID, out.SessionID, e.Project, e.Harness, e.Owner, waited.Round(time.Second))
	// Sending the task may wait for a slow gateway for a long time. It runs on
	// its own, so the queue goes on: the worker is already counted as running,
	// which is what admission looks at.
	d.wmu.Lock()
	w := d.workers[out.WorkerID]
	d.wmu.Unlock()
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		d.finishQueuedStart(ctx, e, out, w, waited)
	}()
}

// finishQueuedStart sends the task of a dequeued start and tells the owner it
// started. When the task cannot be sent, the worker is stopped and the owner is
// told; when the worker ended by itself first, its own end tells the owner.
func (d *Daemon) finishQueuedStart(ctx context.Context, e queuedStart, out protocol.WorkerLaunched, w *worker, waited time.Duration) {
	err := d.sendQueuedStart(ctx, w, protocol.WorkerQueuedStart{Ref: e.ID, Owner: e.Owner, SessionID: out.SessionID,
		Harness: e.Harness, Project: e.Project, Task: e.Task, Title: e.Title, Worktree: out.Worktree, Branch: out.Branch, Base: e.Base,
		ProjectRules: out.ProjectRules, Permissions: e.Permissions, OSSandbox: out.OSSandbox, FromCTO: e.FromCTO})
	if errors.Is(err, errWorkerEnded) {
		d.notStarted(ctx, e, "the worker ended before its task was sent")
		return
	}
	if err != nil {
		if w != nil {
			d.endWorker(w, protocol.StopStartFails)
		}
		if d.stopping() {
			// The stop cut the task send, not the harness. The worker has no
			// task, so it is stopped, and the caller hears what happened.
			d.notStarted(ctx, e, stopInterruptedStartNote)
			return
		}
		d.notStarted(ctx, e, "the worker started, but its task could not be sent, so it was stopped: "+err.Error())
		return
	}
	if w != nil {
		body := protocol.WorkerStartedText(out.SessionID, e.Harness, e.Model, e.Project, d.hostName(), waited, e.Why, e.Title) + protocol.WorkerPermissionsLine(e.Permissions, e.Harness, out.OSSandbox) + "\n"
		if _, err := d.send(ctx, protocol.MsgSend{Sender: out.SessionID, Recipient: e.Owner, Type: protocol.TypeNotification, Body: body}); err != nil {
			d.Logf("worker %s: started notice: %v", w.id, err)
		}
	}
}

// recheckQueued asks the gateway to pass an automatic start through the gate
// again when it leaves the queue. It reports false when the gateway does not
// answer, so an older gateway keeps the model the start queued with.
func (d *Daemon) recheckQueued(ctx context.Context, e *queuedStart) (protocol.WorkerRecheckAnswer, bool) {
	cctx, cancel := context.WithTimeout(withCallWait(ctx, 15*time.Second), 15*time.Second)
	raw, err := d.call(cctx, "worker.recheck", protocol.WorkerRecheck{Ref: e.ID, Owner: e.Owner, Project: e.Project,
		Harness: e.Harness, Model: e.Model, Difficulty: e.DifficultyUsed, Assessment: e.Assessment, NotFamily: e.NotFamily})
	cancel()
	if err != nil {
		d.Logf("worker.recheck queue=%s: %v (keeping the queued model)", e.ID, err)
		return protocol.WorkerRecheckAnswer{}, false
	}
	var answer protocol.WorkerRecheckAnswer
	if err := json.Unmarshal(raw, &answer); err != nil {
		d.Logf("worker.recheck queue=%s: %v (keeping the queued model)", e.ID, err)
		return protocol.WorkerRecheckAnswer{}, false
	}
	return answer, true
}

// applyRecheck writes the gate's answer into the queued start. It returns the
// refusal reason, or "" when the start may go on.
func applyRecheck(e *queuedStart, answer protocol.WorkerRecheckAnswer) string {
	if answer.Refused {
		return answer.Reason
	}
	if answer.Harness == "" || answer.Model == "" {
		return ""
	}
	changed := e.Harness != answer.Harness || e.Model != answer.Model
	e.Harness, e.Model, e.Why = answer.Harness, answer.Model, answer.Why
	if changed && e.Assessment != nil {
		// The pick note belongs to the model it was written for.
		copied := *e.Assessment
		copied.PickerNote = answer.ModelNote
		e.Assessment = &copied
	}
	return ""
}

// startQueuedResume restarts the worker for a queued resume that has room.
func (d *Daemon) startQueuedResume(ctx context.Context, e queuedStart) {
	defer d.releaseWorkerBase(e.Base)
	d.resumeMu.Lock()
	row, ok, err := d.st.workerBySession(e.ResumeSession)
	if !ok || err != nil {
		d.resumeMu.Unlock()
		d.clearStartReservation()
		d.Logf("worker.not_started queue=%s session=%s reason=%q", e.ID, e.ResumeSession, "worker row not found")
		d.notStarted(ctx, e, fmt.Sprintf("worker %s could not be found to restart", e.ResumeSession))
		return
	}
	set := d.workerSettings("")
	if why := d.resumeRefusal(row); why != "" || checkWorkerWorktree(&row) != nil || (row.Worktree == "" && row.StartedAt.Add(set.MaxAge).Before(time.Now())) {
		d.resumeMu.Unlock()
		d.clearStartReservation()
		if why == "" {
			why = fmt.Sprintf("worker %s is no longer waiting to be started again", e.ResumeSession)
		}
		d.Logf("worker.not_started queue=%s session=%s reason=%q", e.ID, e.ResumeSession, why)
		d.notStarted(ctx, e, why)
		return
	}
	release, err := d.claimRelaunch(row.ID, row.SessionID, "resume")
	if err != nil {
		d.resumeMu.Unlock()
		d.clearStartReservation()
		d.Logf("worker.not_started queue=%s session=%s reason=%q", e.ID, e.ResumeSession, err.Error())
		d.notStarted(ctx, e, err.Error())
		return
	}
	w, err := d.runWorkerResume(ctx, row, set)
	release()
	d.resumeMu.Unlock()
	if err != nil {
		d.clearStartReservation()
		if d.stopping() {
			d.Logf("worker.not_started queue=%s session=%s harness=%s owner=%s reason=%q", e.ID, e.ResumeSession, e.Harness, e.Owner, stopInterruptedStartNote)
			d.notStarted(ctx, e, stopInterruptedStartNote)
			return
		}
		d.Logf("worker.not_started queue=%s session=%s harness=%s owner=%s reason=%q", e.ID, e.ResumeSession, e.Harness, e.Owner, err.Error())
		d.notStarted(ctx, e, "the machine had room, but the restart failed: "+err.Error())
		return
	}
	waited := time.Since(e.QueuedAt)
	d.Logf("worker.dequeued queue=%s session=%s project=%s harness=%s owner=%s waited=%s", e.ID, row.SessionID, e.Project, e.Harness, e.Owner, waited.Round(time.Second))
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		d.finishQueuedResume(ctx, e, row, w, waited)
	}()
}

// finishQueuedResume tells the gateway a resumed worker started and sends the started notice.
func (d *Daemon) finishQueuedResume(ctx context.Context, e queuedStart, row workerRow, w *worker, waited time.Duration) {
	err := d.sendQueuedStart(ctx, w, protocol.WorkerQueuedStart{
		Ref:          e.ID,
		Owner:        e.Owner,
		SessionID:    row.SessionID,
		Harness:      row.Harness,
		Project:      row.Project,
		Task:         "",
		Title:        row.Title,
		Worktree:     w.worktree,
		Branch:       w.branch,
		ProjectRules: projectWorkerRules(w.mainPath),
		Permissions:  w.permissions,
		OSSandbox:    w.osSandbox,
		FromCTO:      e.FromCTO,
	})
	if errors.Is(err, errWorkerEnded) {
		d.notStarted(ctx, e, "the worker ended before its restart was confirmed")
		return
	}
	if err != nil {
		if w != nil {
			d.endWorker(w, protocol.StopStartFails)
		}
		if d.stopping() {
			d.notStarted(ctx, e, stopInterruptedStartNote)
			return
		}
		d.notStarted(ctx, e, "the worker restarted, but the gateway could not be told: "+err.Error())
		return
	}
	if w != nil {
		body := protocol.WorkerStartedText(row.SessionID, e.Harness, e.Model, e.Project, d.hostName(), waited, e.Why, e.Title) + protocol.WorkerPermissionsLine(e.Permissions, e.Harness, w.osSandbox) + "\n"
		if _, err := d.send(ctx, protocol.MsgSend{Sender: row.SessionID, Recipient: e.Owner, Type: protocol.TypeNotification, Body: body}); err != nil {
			d.Logf("worker %s: started notice: %v", w.id, err)
		}
	}
}

// errWorkerEnded is a task send that stopped because the worker ended.
var errWorkerEnded = errors.New("the worker ended before its task was sent")

// queuedStartWait is how long the task send of a started worker may take. The
// link waits 20 s for most calls, but the gateway relays this one to the
// owner's machine, and a gateway that is busy or restarting for an upgrade can
// need more. A worker that is running should not end for that.
const queuedStartWait = 2 * time.Minute

// errLinkDownForTaskSend is the end of a task send whose gateway link stayed
// down for the whole deadline of the start.
var errLinkDownForTaskSend = errors.New("the gateway link stayed down past the start's deadline")

// sendQueuedStart asks the gateway to send a started worker its task
// ("worker.queued_start"), with a long deadline. While the link is down it
// waits for it and tries again: a gateway that restarts for a release for a few
// seconds must not lose a start. A refusal, or a link that stays down past the
// deadline, ends the start. The call stops when the worker ends.
func (d *Daemon) sendQueuedStart(ctx context.Context, w *worker, p protocol.WorkerQueuedStart) error {
	wait := d.queuedTaskTimeout()
	cctx, cancel := context.WithTimeout(withCallWait(ctx, wait+5*time.Second), wait)
	defer cancel()
	if w != nil {
		ended := d.workerEnded(w)
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			select {
			case <-ended:
				cancel()
			case <-stop:
			}
		}()
	}
	err := d.sendQueuedStartWhenLinked(cctx, p)
	if err != nil && w != nil {
		select {
		case <-d.workerEnded(w):
			return errWorkerEnded
		default:
		}
	}
	return err
}

// sendQueuedStartWhenLinked makes the task call, and while the answer is
// "not connected" it waits for the link to come back and tries again. The wait
// ends with the deadline of the start (ctx) or when the caller cancels it. The
// gateway answers a repeated call for a start it has closed once with success
// and no second task, so a try after a link that dropped mid-call cannot send
// the task twice.
func (d *Daemon) sendQueuedStartWhenLinked(ctx context.Context, p protocol.WorkerQueuedStart) error {
	pause := d.cfg.BackoffMin
	down := false
	for {
		_, err := d.call(ctx, "worker.queued_start", p)
		if err == nil {
			if down {
				d.Logf("worker task send start=%s: gateway link back", p.Ref)
			}
			return nil
		}
		if !errors.Is(err, errNotConnected) {
			return err
		}
		if !down {
			d.Logf("worker task send start=%s: gateway link down, waiting for it", p.Ref)
			down = true
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return errLinkDownForTaskSend
			}
			return ctx.Err()
		case <-time.After(pause):
		}
		pause = min(pause*2, d.cfg.BackoffMax)
	}
}

// notStarted tells the gateway that a start will not become a worker. The
// gateway records an event for the TUI feed and sends the owner a notice from
// the reserved agent-net sender. This machine never sends it: a notice sent as
// this machine's owner session would carry the owner's label and authority.
//
// The report is kept in daemon.db and tried a few times with a growing pause
// while the gateway does not answer or the link is down. It stops when the
// gateway accepts or refuses it. A report that was not taken is sent after the
// next connect, also after a restart (start_outcome.go).
func (d *Daemon) notStarted(ctx context.Context, e queuedStart, why string) {
	p := protocol.WorkerNotStarted{Ref: e.ID, Owner: e.Owner, Project: e.Project, Harness: e.Harness, Reason: why, Permissions: e.Permissions}
	d.reportStartOutcome(ctx, notStartedOutcomeKey(e.ID), outcomeNotStarted, p)
}

// notStartedTries is how many times a not-started report is made.
const notStartedTries = 5

// sendQueuedTask handles "worker.task": a queued start has become a worker on
// another machine, and this machine holds the owner, so it sends the task as
// the owner would have.
func (d *Daemon) sendQueuedTask(ctx context.Context, p protocol.WorkerQueuedStart) error {
	if p.Owner == "" || p.SessionID == "" || d.sessionByID(p.Owner) == nil {
		return errors.New("the owner of this queued start is not a session of this machine")
	}
	charter := d.charterBrief(ctx, p.Project)
	_, err := d.send(ctx, protocol.MsgSend{Sender: p.Owner, Recipient: p.SessionID, Type: protocol.TypeRequest, WorkerTask: true, WorkerTaskRef: p.Ref,
		Body: protocol.WorkerTaskBodyBriefBar(p.Harness, protocol.WorkerBrief{Notes: p.Task}, p.Worktree, p.Branch, p.Base, p.ProjectRules, charter, p.Permissions, p.OSSandbox, d.SettingsSnapshot(), p.Project, d.barOf(ctx, p.Project))})
	if err == nil {
		d.queuedStartBegan(p.Ref, p.SessionID)
	}
	return err
}

// cancelQueued removes a queued start. Only its owner or the person at a
// command line may.
func (d *Daemon) cancelQueued(id, requester string, asOwner bool, validate ...bool) error {
	entries, err := d.st.queue()
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.ID != id && e.ResumeSession != id {
			continue
		}
		if !asOwner && requester != e.Owner {
			return errors.New("only the session that queued the start, or the person at the command line, can cancel it")
		}
		if len(validate) > 0 && validate[0] {
			return nil
		}
		if !d.st.removeQueued(e.ID) {
			break
		}
		d.Logf("worker.queue_cancelled queue=%s project=%s owner=%s by=%s", e.ID, e.Project, e.Owner, requester)
		return nil
	}
	return fmt.Errorf("no worker with session %s runs on this machine (no queued start has that ID)", id)
}

// reserveWorkerBaseLocked keeps a branch used by an admitted start until its
// worktree checkout has finished. The caller holds qmu.
func (d *Daemon) reserveWorkerBaseLocked(base string) {
	if base == "" {
		return
	}
	if d.startingBases == nil {
		d.startingBases = make(map[string]int)
	}
	d.startingBases[base]++
}

func (d *Daemon) reserveWorkerBase(base string) {
	d.qmu.Lock()
	defer d.qmu.Unlock()
	d.reserveWorkerBaseLocked(base)
}

func (d *Daemon) releaseWorkerBase(base string) {
	if base == "" {
		return
	}
	d.qmu.Lock()
	defer d.qmu.Unlock()
	if d.startingBases[base] <= 1 {
		delete(d.startingBases, base)
	} else {
		d.startingBases[base]--
	}
}

func (d *Daemon) queuedTaskTimeout() time.Duration {
	if d.cfg.testQueuedTaskTimeout > 0 {
		return d.cfg.testQueuedTaskTimeout
	}
	return queuedStartWait
}
