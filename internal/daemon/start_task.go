package daemon

import (
	"context"
	"errors"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A worker that starts after the gateway has had its answer gets its task here:
// the machine that runs it reports to the gateway, and the owner's machine sends
// the task. Starts that find no room wait at the gateway, never here.

// stopInterruptedStartNote is the reason the caller gets when a daemon stop
// interrupts a start while it is launching. The harness error such a stop
// causes, like a plugin that did not load or stopped at a step, or a live model lookup that
// failed, would read as a broken install. This says only what happened.
const stopInterruptedStartNote = "a daemon restart interrupted this start while it was launching, so the worker did not run. Start it again when the machine is back"

// errWorkerEnded is a task send that stopped because the worker ended.
var errWorkerEnded = errors.New("the worker ended before its task was sent")

// queuedStartWait is how long one task-send call may take. It matches the
// gateway's own wait for the owner's machine to send the task. A call that gets
// no answer is tried again: a gateway that is busy or restarting must not end a
// worker that is already running.
const queuedStartWait = 2 * time.Minute

// sendQueuedStart asks the gateway to send a started worker its task
// ("worker.queued_start"). A call that gets no answer, a link that drops, or a
// gateway that asks for the call again does not end a worker that is running:
// the send waits and tries again, the way the machine repeats a not-started
// report. Only a real refusal ends the start. The send stops when the worker
// ends; a start whose task never comes is ended by the worker's own idle limit.
func (d *Daemon) sendQueuedStart(ctx context.Context, w *worker, p protocol.WorkerQueuedStart) error {
	cctx, cancel := context.WithCancel(ctx)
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

// sendQueuedStartWhenLinked makes the task call, and tries it again while the
// gateway does not answer, asks for the call again (another send for the same
// start may still be in flight), or the link is down. The wait ends when the
// caller cancels it, and a real refusal ends it. The gateway answers a repeated
// call for a start it has closed once with success and no second task, so a try
// after a call that did land cannot send the task twice.
func (d *Daemon) sendQueuedStartWhenLinked(ctx context.Context, p protocol.WorkerQueuedStart) error {
	wait := d.queuedTaskTimeout()
	pause := d.cfg.BackoffMin
	waiting := false
	for {
		_, err := d.call(withCallWait(ctx, wait), "worker.queued_start", p)
		if err == nil {
			if waiting {
				d.Logf("worker task send start=%s: the gateway has it", p.Ref)
			}
			return nil
		}
		switch {
		case errors.Is(err, errNotConnected):
			if !waiting {
				d.Logf("worker task send start=%s: gateway link down, waiting for it", p.Ref)
			}
		case errors.Is(err, errGatewayTimeout):
			if !waiting {
				d.Logf("worker task send start=%s: the gateway did not answer, trying again", p.Ref)
			}
		case errors.Is(err, errGatewayRetry):
			if !waiting {
				d.Logf("worker task send start=%s: the gateway asked for the call again, trying again", p.Ref)
			}
		default:
			return err
		}
		waiting = true
		select {
		case <-ctx.Done():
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
func (d *Daemon) notStarted(ctx context.Context, l protocol.WorkerLaunch, why string) {
	// A stop that has begun is the reason, whatever error it caused.
	if d.stopping() {
		why = stopInterruptedStartNote
	}
	p := protocol.WorkerNotStarted{Ref: l.StartRef, Owner: l.Owner, Project: l.Project, Harness: l.Harness, Reason: why, Permissions: l.Permissions}
	d.reportStartOutcome(ctx, notStartedOutcomeKey(l.StartRef), outcomeNotStarted, p)
}

// notStartedTries is how many times a not-started report is made.
const notStartedTries = 5

// sendQueuedTask handles "worker.task": a start has become a worker on
// another machine, and this machine holds the owner, so it sends the task as
// the owner would have. The idempotency key comes from the start, so a relay
// that is repeated for the same start stores the task once.
func (d *Daemon) sendQueuedTask(ctx context.Context, p protocol.WorkerQueuedStart) error {
	// The CTO is a network session of this machine, not a harness session in
	// the daemon's own table, so it is named here as well.
	if p.Owner == "" || p.SessionID == "" || (d.sessionByID(p.Owner) == nil && p.Owner != d.ctoSessionID()) {
		return errors.New("the owner of this queued start is not a session of this machine")
	}
	if d.taskHeldBack(p.SessionID) {
		return errStartCancelled
	}
	key := ""
	if p.Ref != "" {
		// One key per start: a relayed task that is sent again stores once.
		key = "wtask:" + p.Ref
	}
	charter := d.charterBrief(ctx, p.Project)
	_, err := d.send(ctx, protocol.MsgSend{Sender: p.Owner, Recipient: p.SessionID, Type: protocol.TypeRequest, WorkerTask: true, WorkerTaskRef: p.Ref,
		IdempotencyKey: key,
		Body:           protocol.WorkerTaskBodyBrief(p.Harness, protocol.WorkerBrief{Notes: p.Task}, p.Worktree, p.Branch, p.Base, p.ProjectRules, charter, p.Permissions, p.OSSandbox, d.SettingsSnapshot(), p.Project)})
	if err == nil {
		d.queuedStartBegan(p.Ref, p.SessionID)
	}
	return err
}

func (d *Daemon) queuedTaskTimeout() time.Duration {
	if d.cfg.testQueuedTaskTimeout > 0 {
		return d.cfg.testQueuedTaskTimeout
	}
	return queuedStartWait
}
