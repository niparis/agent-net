package daemon

import (
	"context"

	"github.com/niparis/agent-net/internal/protocol"
)

// Holding and delivering a harness turn that arrives while another runs.

// queueWorkerEnd keeps end notices in decision order without holding up the
// worker loop. The worker stays registered until its notice and cleanup finish,
// so a resume cannot change the facts that go into the notice.
func (d *Daemon) queueWorkerEnd(fn func()) <-chan struct{} {
	d.workerEndMu.Lock()
	previous := d.workerEndTail
	done := make(chan struct{})
	d.workerEndTail = done
	// Register before Stop closes admission and waits for background work. An
	// end already in progress when admission closes must still send (or reach
	// the durable outbox), so its producer finishes it inline during shutdown.
	d.bgMu.Lock()
	background := !d.bgClosed
	if background {
		d.bg.Add(1)
	}
	d.bgMu.Unlock()
	d.workerEndMu.Unlock()
	run := func() {
		defer close(done)
		if previous != nil {
			<-previous
		}
		fn()
	}
	if background {
		go func() {
			defer d.bg.Done()
			run()
		}()
	} else {
		run()
	}
	return done
}

// queueOpenCodeTurn keeps later prompts in the daemon until the current turn
// hands back or becomes idle. This keeps them out of a process being ended.
// A message that arrives while the hand-back is in flight is refused, so
// onDeliver waits for the worker to end and starts it again instead of
// queueing a message that the end would have to retire.
func (d *Daemon) queueOpenCodeTurn(w *worker, m protocol.Message) (queued, retry bool) {
	return d.queueWorkerTurn(w, m, false)
}

// queueAutoTurn queues the daemon's own automatic continue. It is allowed
// while a partial hand-back is being recorded, because it continues the turn
// that just ended rather than starting a caller's turn.
func (d *Daemon) queueAutoTurn(w *worker, m protocol.Message) (queued, retry bool) {
	return d.queueWorkerTurn(w, m, true)
}

func (d *Daemon) queueWorkerTurn(w *worker, m protocol.Message, automatic bool) (queued, retry bool) {
	d.wmu.Lock()
	reset := func() {}
	defer func() {
		d.wmu.Unlock()
		reset()
	}()
	if d.workers[w.id] != w || w.stopping || w.doneStatus != "" || (w.handingBack && !automatic) {
		return false, true
	}
	if w.harness != "opencode" && w.harness != "agy" {
		return false, false
	}
	if w.turnAwaitingStart && w.turnMessageID == m.ID {
		return true, false
	}
	if !w.turnActive {
		w.idleFollowUp = w.idleNoticeSent && m.From == w.owner
		reset = d.resetIdleNoticeLocked(w)
		w.turnActive = true
		return false, false
	}
	for _, queued := range w.turnQueue {
		if queued.ID == m.ID {
			if automatic {
				w.markAutoTurnLocked(m.ID)
			}
			return true, false
		}
	}
	w.turnQueue = append(w.turnQueue, m)
	if automatic {
		w.markAutoTurnLocked(m.ID)
	}
	return true, false
}

// markAutoTurnLocked records that a queued turn is the daemon's own automatic
// continue, not a caller message. Callers hold d.wmu.
func (w *worker) markAutoTurnLocked(id string) {
	if w.autoTurns == nil {
		w.autoTurns = make(map[string]bool)
	}
	w.autoTurns[id] = true
}

// autoTurnLocked reports whether a message is the daemon's own automatic
// continue. Callers hold d.wmu.
func (w *worker) autoTurnLocked(id string) bool {
	return w.autoTurns[id]
}

// hasAutoTurnLocked reports whether an automatic continue waits in turnQueue.
// Callers hold d.wmu.
func (w *worker) hasAutoTurnLocked() bool {
	for _, m := range w.turnQueue {
		if w.autoTurnLocked(m.ID) {
			return true
		}
	}
	return false
}

func (d *Daemon) deliverQueuedWorkerTurn(m protocol.Message) {
	ctx := context.Background()
	// A hand-back can drain the queue before onDeliver has saved dispatched.
	// Wait for that push to finish before claiming the actual harness write.
	for {
		d.mu.Lock()
		done := d.inflight[m.ID]
		d.mu.Unlock()
		if done == nil {
			break
		}
		<-done
	}
	if !d.startDelivery(ctx, m) {
		return
	}
	defer d.releaseDelivery(m.ID)
	ls := d.sessionByID(m.To)
	if ls == nil {
		d.finishDelivery(ctx, m, Result{Detail: "worker session is gone"})
		return
	}
	d.noteAsk(m)
	res := d.deliverTo(context.Background(), ls, m)
	d.finishDelivery(ctx, m, res)
}

// An OpenCode turn that did not hand back can finish normally. Let the next
// queued prompt run, or mark the worker ready for the next message.
func (d *Daemon) openCodeTurnIdle(session string) bool {
	d.wmu.Lock()
	var next *protocol.Message
	pending := false
	for _, w := range d.workers {
		if w.sessionID != session || (w.harness != "opencode" && w.harness != "agy") || w.stopping || w.doneStatus != "" {
			continue
		}
		if w.turnAwaitingStart {
			pending = true
			break
		}
		if w.handingBack {
			// A caller message in the queue belongs to the hand-back and is
			// retired when it finishes. Only the daemon's own automatic
			// continue may start while the hand-back is recorded.
			idx := -1
			for i, m := range w.turnQueue {
				if w.autoTurnLocked(m.ID) {
					idx = i
					break
				}
			}
			if idx < 0 {
				// The hand-back may queue its automatic continue after this
				// idle report; reopening the queue checks it again.
				w.turnIdleDuringHandback = true
				break
			}
			m := w.turnQueue[idx]
			w.turnQueue = append(w.turnQueue[:idx], w.turnQueue[idx+1:]...)
			w.turnAwaitingStart = true
			w.turnMessageID = m.ID
			pending = true
			next = &m
			break
		}
		if len(w.turnQueue) == 0 {
			w.turnActive = false
			break
		}
		// Start an automatic continue before caller messages that waited for
		// the hand-back it continues.
		idx := 0
		for i, m := range w.turnQueue {
			if w.autoTurnLocked(m.ID) {
				idx = i
				break
			}
		}
		m := w.turnQueue[idx]
		w.turnQueue = append(w.turnQueue[:idx], w.turnQueue[idx+1:]...)
		w.turnAwaitingStart = true
		w.turnMessageID = m.ID
		pending = true
		next = &m
		break
	}
	d.wmu.Unlock()
	if next != nil {
		d.goBackground(func() { d.deliverQueuedWorkerTurn(*next) })
	}
	return pending
}

// retireQueuedMessages is retireQueuedMessage for the messages that waited in
// a worker's turn queue.
func (d *Daemon) retireQueuedMessages(ctx context.Context, session string, msgs []protocol.Message) {
	for _, m := range msgs {
		d.retireQueuedMessage(ctx, session, m.ID, m.From)
	}
}

// waitsForTurnLocked reports whether the daemon already took this message in
// and it still waits in the worker's turn queue. The caller holds d.wmu.
func (w *worker) waitsForTurnLocked(id string) bool {
	if w.turnMessageID == id && w.turnAwaitingStart {
		return true
	}
	for _, m := range w.turnQueue {
		if m.ID == id {
			return true
		}
	}
	return false
}

// retiredTurnLocked reports whether a hand-back took this message out of the
// worker's turn queue. The caller holds d.wmu.
func (w *worker) retiredTurnLocked(id string) bool {
	return w.retiredTurns[id]
}

// retireQueuedMessage marks a message that waited for a worker's turn when the
// worker handed back as delivered. The worker ends, so the harness never sees
// it, and the gateway must not hold it for a retry that will not come. The
// hand-back takes the message out of the queue under the worker lock, so a
// message the daemon took in after that point goes to the resume path instead
// and still starts the worker again.
func (d *Daemon) retireQueuedMessage(ctx context.Context, session, id, from string) {
	// The push that queued this message may still be saving its dispatched
	// record. Let it finish, so the retirement is the last state the gateway
	// hears for this message.
	for {
		d.mu.Lock()
		done := d.inflight[id]
		d.mu.Unlock()
		if done == nil {
			break
		}
		<-done
	}
	delivered := d.st.isDelivered(id)
	if err := d.st.markDelivered(id); err != nil {
		d.Logf("worker.message_retired session=%s message=%s: %v", session, id, err)
		return
	}
	if !delivered {
		d.sendUpdate(ctx, id, protocol.StateDelivered, "retired at the worker's hand-back")
	}
	d.Logf("worker.message_retired session=%s message=%s from=%s reason=queued_before_handback", session, id, from)
}
