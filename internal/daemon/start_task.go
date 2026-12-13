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

func (d *Daemon) queuedTaskTimeout() time.Duration {
	if d.cfg.testQueuedTaskTimeout > 0 {
		return d.cfg.testQueuedTaskTimeout
	}
	return queuedStartWait
}
