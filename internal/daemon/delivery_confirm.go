package daemon

import (
	"context"
	"time"
)

// The delivery confirm (decision 0171, part b). A message the daemon delivered
// to a session should start a turn. When none starts within the wait, the daemon
// delivers once more, then restarts the session with the message as its first
// prompt. On 2026-11-16 the running CTO's inbox accepted a message and Claude
// never started a turn for it, which is why the check exists.
//
// Each check reads what the harness reports, once: the OpenCode conversation
// or the queued-message notice that Codex sends. A session that is busy at a
// check is not redelivered to, because its harness takes the message when the
// turn ends. The check waits again on the same cadence, so nothing spins.

// ctoMessageIDKey carries the network message ID of a delivery to the CTO, so
// the frame and the log lines name the message the owner sees.
type ctoMessageIDKey struct{}

func withCTOMessageID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, ctoMessageIDKey{}, id)
}

// deliveryConfirmWaitDefault is how long a session may leave a delivered
// message without starting a turn before the daemon acts.
const deliveryConfirmWaitDefault = 20 * time.Second

// deliveryWatch is the check of one delivered message. The closures do the work
// of one harness; the loop in runDeliveryWatch decides what to do with the answers.
type deliveryWatch struct {
	// label prefixes the log lines: "cto" for the CTO, "session" for the rest.
	label string
	msgID string
	// check handles harnesses that need an atomic recovery decision. It returns
	// true when the check is finished.
	check func(ctx context.Context) bool
	// gone reports that the session no longer runs the conversation that took
	// the delivery.
	gone func() bool
	// busy reports that the session runs a turn now.
	busy func(ctx context.Context) bool
	// taken reports that a turn started for the message since the delivery.
	taken func(ctx context.Context) bool
	// redeliver sends the message once more. Nil means an accepted delivery
	// cannot safely be repeated. It reports whether the check goes on.
	redeliver func(ctx context.Context) bool
	// restart starts the session with the message as its first prompt. Nil when
	// the harness has no restart.
	restart func(ctx context.Context)
	// unconfirmed runs when a harness with no restart still shows no turn after
	// the redelivery. Nil when nothing is done then.
	unconfirmed func(ctx context.Context)
	// done runs when the check ends, however it ends. Nil when nothing is kept.
	done func()
}

// pendingCheck is the one delivery check a session has at a time.
type pendingCheck struct {
	cancel context.CancelFunc
}

// confirmDelivery starts the check of one delivered message, in the background. A
// session has one check at a time: the newest message is the one that must be taken,
// so its check replaces the older one. The check ends when the message is taken, when
// the session goes offline, ends or is archived, when agent-net stops it, or when the
// daemon stops. It does nothing in a test that turns the check off, or before the
// daemon's context exists.
func (d *Daemon) confirmDelivery(key string, w deliveryWatch) {
	if d.cfg.testNoDeliveryConfirm || d.ctoCtx == nil {
		if w.done != nil {
			w.done()
		}
		return
	}
	ctx, cancel := context.WithCancel(d.ctoCtx)
	p := &pendingCheck{cancel: cancel}
	d.checksMu.Lock()
	if d.checks == nil {
		d.checks = map[string]*pendingCheck{}
	}
	if prev := d.checks[key]; prev != nil {
		prev.cancel()
	}
	d.checks[key] = p
	d.checksMu.Unlock()
	end := func() {
		d.checksMu.Lock()
		if d.checks[key] == p {
			delete(d.checks, key)
		}
		d.checksMu.Unlock()
		cancel()
	}
	if !d.goBackground(func() {
		defer end()
		d.runDeliveryWatch(ctx, w)
	}) {
		end()
		if w.done != nil {
			w.done()
		}
	}
}

// runDeliveryWatch is the one sequence of checks for every harness. Only a
// check that finds the session idle and the message untaken goes on to the next
// step: one redelivery, then a restart.
func (d *Daemon) runDeliveryWatch(ctx context.Context, w deliveryWatch) {
	d.checkRuns.Add(1)
	defer d.checkRuns.Add(-1)
	if w.done != nil {
		defer w.done()
	}
	// attempt counts redeliveries only. A busy check waits again without counting.
	attempt := 1
	for {
		if !d.waitDeliveryCheck(ctx) {
			return
		}
		if w.gone() {
			d.Logf("%s.delivery_unconfirmed msg=%s reason=cto_changed", w.label, w.msgID)
			return
		}
		if w.check != nil {
			if w.check(ctx) {
				return
			}
			continue
		}
		if w.taken(ctx) {
			d.Logf("%s.delivery_confirmed msg=%s attempt=%d", w.label, w.msgID, attempt)
			return
		}
		if w.busy(ctx) {
			continue
		}
		if attempt == 1 && w.redeliver == nil {
			d.Logf("%s.delivery_unconfirmed msg=%s reason=no_confirmation", w.label, w.msgID)
			return
		}
		if attempt == 1 {
			d.Logf("%s.delivery_retry msg=%s", w.label, w.msgID)
			if !w.redeliver(ctx) {
				return
			}
			attempt = 2
			continue
		}
		if w.restart == nil {
			d.Logf("%s.delivery_unconfirmed msg=%s reason=no_restart", w.label, w.msgID)
			if w.unconfirmed != nil {
				w.unconfirmed(ctx)
			}
			return
		}
		d.Logf("%s.restart_for_delivery msg=%s", w.label, w.msgID)
		w.restart(ctx)
		return
	}
}

// waitDeliveryCheck sleeps for one check interval. It reports false when the
// daemon stops first.
func (d *Daemon) waitDeliveryCheck(ctx context.Context) bool {
	wait := d.cfg.deliveryConfirmWait
	if wait <= 0 {
		wait = deliveryConfirmWaitDefault
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
