package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A complete hand-back whose change record timed out is sent again in the
// background, on the retry schedule of the push. The gateway keeps one open
// change per branch and head, and answers a repeated submit with the change it
// already has. So a record that was stored before the timeout is found, not
// stored twice.

// handbackRecordNoticeKeyPrefix marks the idempotency key of a record retry's
// notice.
const handbackRecordNoticeKeyPrefix = "handback-record:"

// handbackRecordRetryProblem is what the hand-back notice says about a record
// that is retried. It is only added when a retry is started.
const handbackRecordRetryProblem = "agent-net is retrying the change record and will send a notice when it is recorded or the retries have failed"

// retryableRecordError reports whether a failed change.submit may succeed when
// it is sent again: its time ran out, the gateway did not answer in time, or
// the gateway asked for a retry. A refusal repeats. A lost link has its own
// path (handbackRecord.offline).
func retryableRecordError(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errGatewayTimeout) || errors.Is(err, errGatewayRetry)
}

// scheduleHandbackRecordRetry starts the background send of a record that timed
// out. It reports whether one started. No daemon lock is held across the
// gateway calls it makes.
func (d *Daemon) scheduleHandbackRecordRetry(w *worker, q protocol.ChangeSubmitRequest) bool {
	delays := d.handbackPushRetrySchedule()
	if len(delays) == 0 {
		return false
	}
	ctx := d.workerStreamCtx
	if ctx == nil {
		ctx = context.Background()
	}
	return d.goBackground(func() { d.retryHandbackRecord(ctx, w, q, delays) })
}

// retryHandbackRecord sends the record again after each wait. It stops at the
// first answer that is not a timeout, and sends one notice for the outcome.
func (d *Daemon) retryHandbackRecord(ctx context.Context, w *worker, q protocol.ChangeSubmitRequest, delays []time.Duration) {
	logf := func(format string, args ...any) {
		all := append([]any{w.id, w.sessionID, q.Branch, shortHash(q.HeadCommit)}, args...)
		d.Logf("worker.delivery_record_retry worker=%s session=%s branch=%s head=%s "+format, all...)
	}
	attempts := 0
	var lastErr error
	for _, wait := range delays {
		if !handbackPushWait(ctx, wait) {
			return
		}
		attempts++
		recordCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), d.deliveryBudget())
		out, err := d.submitChangeRequest(recordCtx, &q)
		stop()
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			id := out.Change.Change.ID
			d.wmu.Lock()
			w.changeID = id
			d.wmu.Unlock()
			logf("attempt=%d change=%s revision=%d result=recorded", attempts, id, out.Change.Change.Revision)
			d.sendHandbackRecordNotice(ctx, w, q, protocol.StatusDone,
				fmt.Sprintf("change %s is recorded for branch %s at %s after a retry; the caller can report steps on it", id, q.Branch, shortHash(q.HeadCommit)))
			return
		}
		lastErr = err
		logf("attempt=%d error=%q", attempts, pushErrorText(err))
		if !retryableRecordError(err) {
			break
		}
	}
	if ctx.Err() != nil {
		return
	}
	errText := pushErrorText(lastErr)
	logf("result=failed attempts=%d error=%q", attempts, errText)
	d.sendHandbackRecordNotice(ctx, w, q, protocol.StatusFailed,
		fmt.Sprintf("the change for branch %s at %s was not recorded after %d attempts: %s", q.Branch, shortHash(q.HeadCommit), attempts, errText))
}

// sendHandbackRecordNotice sends the caller one worker notice about a retried
// record, through the worker's session. It never starts a new worker turn.
func (d *Daemon) sendHandbackRecordNotice(ctx context.Context, w *worker, q protocol.ChangeSubmitRequest, status, note string) {
	if ctx.Err() != nil {
		return
	}
	noticeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	body := "[agent-net worker notice]\nstatus: " + status + "\nnote: " + note
	key := handbackRecordNoticeKeyPrefix + w.id + ":" + q.HeadCommit
	if _, err := d.sendWorkerNoticeBody(noticeCtx, w, body, "", "", key); err != nil {
		d.Logf("worker.delivery_record_retry worker=%s session=%s branch=%s head=%s notice_error=%q", w.id, w.sessionID, q.Branch, shortHash(q.HeadCommit), err.Error())
	}
}
