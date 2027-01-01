package daemon

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// handbackLine is the record state of one line of work: a worker and the
// workers that continue it. While one of its change record retries is pending,
// the line holds the head of its latest complete hand-back. A retry sends its
// head only while that head is still the latest, so an older head never goes
// back on top of a newer one.
type handbackLine struct {
	mu      sync.Mutex
	sent    *sync.Cond // signalled when a retry's change.submit ends
	head    string     // the head of the latest complete hand-back of the line
	sending int        // retry change.submit calls in flight
	pending int        // record retries of the line not yet ended; guarded by Daemon.wmu
}

func newHandbackLine(head string) *handbackLine {
	l := &handbackLine{head: head}
	l.sent = sync.NewCond(&l.mu)
	return l
}

// setHead makes head the latest head of the line. No retry starts a send of an
// older head after it. It then waits for a send already in flight, so that send
// lands before the newer head does. The wait holds no daemon lock.
func (l *handbackLine) setHead(head string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.head = head
	for l.sending > 0 {
		l.sent.Wait()
	}
}

// claimSend reserves a retry's send of head. It reports false when head is no
// longer the latest, and then the retry stops without sending.
func (l *handbackLine) claimSend(head string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.head != head {
		return false
	}
	l.sending++
	return true
}

// endSend ends a send that claimSend reserved.
func (l *handbackLine) endSend() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sending--
	l.sent.Broadcast()
}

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
	line := d.retainRecordLine(w.id, q.HeadCommit)
	if !d.goBackground(func() { d.retryHandbackRecord(ctx, w, q, delays, line) }) {
		d.releaseRecordLine(line)
		return false
	}
	return true
}

// recordLineOf returns the record line of worker id while one of its record
// retries is pending, and nil otherwise.
func (d *Daemon) recordLineOf(id string) *handbackLine {
	d.wmu.Lock()
	defer d.wmu.Unlock()
	return d.handbackLines[id]
}

// retainRecordLine registers a pending record retry of worker id. The retry
// joins the line the worker already has, or starts one at head.
func (d *Daemon) retainRecordLine(id, head string) *handbackLine {
	d.wmu.Lock()
	defer d.wmu.Unlock()
	if d.handbackLines == nil {
		d.handbackLines = map[string]*handbackLine{}
	}
	line := d.handbackLines[id]
	if line == nil {
		line = newHandbackLine(head)
		d.handbackLines[id] = line
	}
	line.pending++
	return line
}

// releaseRecordLine ends a pending record retry of line. When none is left, the
// line is forgotten under every worker ID that names it.
func (d *Daemon) releaseRecordLine(line *handbackLine) {
	d.wmu.Lock()
	defer d.wmu.Unlock()
	line.pending--
	if line.pending > 0 {
		return
	}
	for id, l := range d.handbackLines {
		if l == line {
			delete(d.handbackLines, id)
		}
	}
}

// shareRecordLine gives worker to the record line of the worker it continues,
// while a record retry of that line is pending.
func (d *Daemon) shareRecordLine(from, to string) {
	d.wmu.Lock()
	defer d.wmu.Unlock()
	if line := d.handbackLines[from]; line != nil && to != "" {
		d.handbackLines[to] = line
	}
}

// retryHandbackRecord sends the record again after each wait. Before each send
// it checks that its head is still the latest of the line: when a newer
// complete hand-back of the line has submitted another head, it stops quietly.
// It stops at the first answer that is neither a timeout nor a lost link, and
// sends one notice for the outcome.
func (d *Daemon) retryHandbackRecord(ctx context.Context, w *worker, q protocol.ChangeSubmitRequest, delays []time.Duration, line *handbackLine) {
	defer d.releaseRecordLine(line)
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
		if hold := d.cfg.testRecordRetryHold; hold != nil {
			select {
			case <-hold:
			case <-ctx.Done():
				return
			}
		}
		if !line.claimSend(q.HeadCommit) {
			logf("attempt=%d result=superseded", attempts+1)
			return
		}
		attempts++
		recordCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), d.deliveryBudget())
		out, err := d.submitChangeRequest(recordCtx, &q)
		stop()
		if ctx.Err() != nil {
			line.endSend()
			return
		}
		if err == nil {
			id := out.Change.Change.ID
			d.wmu.Lock()
			w.changeID = id
			if cur := d.workers[w.id]; cur != nil && cur != w && cur.changeID == "" {
				cur.changeID = id
			}
			write := d.workerWrites.next(func() {
				if err := d.st.setWorkerChangeID(w.id, id); err != nil {
					d.Logf("worker %s: save change %s: %v", w.id, id, err)
				}
			})
			d.wmu.Unlock()
			write()
			line.endSend()
			logf("attempt=%d change=%s revision=%d result=recorded", attempts, id, out.Change.Change.Revision)
			d.sendHandbackRecordNotice(ctx, w, q, protocol.StatusDone,
				fmt.Sprintf("change %s is recorded for branch %s at %s after a retry; the caller can report steps on it", id, q.Branch, shortHash(q.HeadCommit)))
			return
		}
		line.endSend()
		lastErr = err
		logf("attempt=%d error=%q", attempts, pushErrorText(err))
		// A lost link is waited out like a timeout: the next wait may find the
		// gateway back. The first submit keeps its offline path (see submitHandbackChangeFrom).
		if !retryableRecordError(err) && !errors.Is(err, errNotConnected) {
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
