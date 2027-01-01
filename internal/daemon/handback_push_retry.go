package daemon

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// Hand-back pushes for remote step owners. The hand-back waits half its record
// budget for the push. A push still running then is not killed: it goes on in
// the background, and the retry takes its result. A push that failed does not
// hold the change back, so the daemon retries it in the background. It sends
// one short notice when the branch reaches origin or when every retry has
// failed.

// handbackPushNoticeKeyPrefix marks the idempotency key of a retried push
// notice.
const handbackPushNoticeKeyPrefix = "handback-push:"

// handbackPushFirstProblem is the hand-back's text for a first push that failed
// before the hand-back stopped waiting for it.
const handbackPushFirstProblem = "first push to origin failed for the remote step owner; agent-net is retrying and will send a notice when the branch is on origin or the retries have failed"

// handbackPushRunningProblem is the hand-back's text for a first push still
// running when the hand-back stopped waiting. It never says the push failed.
const handbackPushRunningProblem = "the push to origin for the remote step owner is still running, so the branch may not be on origin yet; agent-net will send a notice when it is on origin, or when the retries have ended without it"

// handbackPushRetryDelays is how long the daemon waits before each retry: about
// 30 minutes in all.
var handbackPushRetryDelays = []time.Duration{
	30 * time.Second,
	time.Minute,
	2 * time.Minute,
	5 * time.Minute,
	10 * time.Minute,
	12 * time.Minute,
}

// handbackPushJob is one push of a worker's branch to origin for a remote step
// owner. dir is the project's main repository, which outlives the worktree
// folder. The lease is the force-with-lease head to expect on an agent-net
// worker branch, empty for a plain push. workerPushed says the worker had
// already pushed this head, so a later push is not recorded as the daemon's.
// running is set while the first push still runs in the background. Its
// result arrives on it once.
type handbackPushJob struct {
	dir, branch, head, tracked string
	lease                      bool
	workerPushed               bool
	changeID                   string
	running                    <-chan error
}

func handbackPushArgs(job handbackPushJob) []string {
	args := []string{"push", "origin"}
	if job.lease {
		args = append(args, "--force-with-lease=refs/heads/"+job.branch+":"+job.tracked)
	}
	return append(args, job.head+":refs/heads/"+job.branch)
}

func (d *Daemon) pushHandbackBranch(ctx context.Context, job handbackPushJob) error {
	_, err := gitOut(ctx, job.dir, handbackPushArgs(job)...)
	return err
}

// handbackPushContext is the context a hand-back push runs under. It is the
// daemon's, not the hand-back's, because a push can outlive the hand-back.
func (d *Daemon) handbackPushContext() context.Context {
	if d.workerStreamCtx != nil {
		return d.workerStreamCtx
	}
	return context.Background()
}

// outcome names a push job's state for the daemon log.
func (j *handbackPushJob) outcome() string {
	if j.running != nil {
		return "running"
	}
	return "failed"
}

// handbackPushOnOrigin reports whether origin's branch already points at the
// job's head. A first push can time out while still completing on the remote.
func handbackPushOnOrigin(ctx context.Context, job handbackPushJob) (bool, error) {
	out, err := gitOut(ctx, job.dir, "ls-remote", "origin", "refs/heads/"+job.branch)
	if err != nil {
		return false, err
	}
	want := "refs/heads/" + job.branch
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == job.head && fields[1] == want {
			return true, nil
		}
	}
	return false, nil
}

func (d *Daemon) handbackPushRetrySchedule() []time.Duration {
	if d.cfg.testHandbackPushRetryDelays != nil {
		return d.cfg.testHandbackPushRetryDelays
	}
	return handbackPushRetryDelays
}

// scheduleHandbackPushRetry starts the background retry of a failed hand-back
// push. No daemon lock is held across the git calls it makes.
func (d *Daemon) scheduleHandbackPushRetry(w *worker, job handbackPushJob) {
	// A running first push needs this watcher even with no retries, so its
	// landed notice still goes out.
	if len(d.handbackPushRetrySchedule()) == 0 && job.running == nil {
		return
	}
	ctx := d.handbackPushContext()
	if !d.goBackground(func() { d.retryHandbackPush(ctx, w, job) }) {
		d.Logf("worker.handback_push_retry worker=%s session=%s branch=%s head=%s result=skipped", w.id, w.sessionID, job.branch, job.head)
	}
}

// retryHandbackPush takes the result of a first push still running in the
// background, then retries the push on its backoff, checking origin first so a
// push that already landed is not sent again. It sends one notice for the
// outcome.
func (d *Daemon) retryHandbackPush(ctx context.Context, w *worker, job handbackPushJob) {
	delays := d.handbackPushRetrySchedule()
	logf := func(format string, args ...any) {
		all := append([]any{w.id, w.sessionID, job.branch, job.head}, args...)
		d.Logf("worker.handback_push_retry worker=%s session=%s branch=%s head=%s "+format, all...)
	}
	var lastErr error
	if job.running != nil {
		// Take the running push's result rather than start a second push beside it.
		select {
		case <-ctx.Done():
			return
		case err := <-job.running:
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				logf("first_push result=pushed")
				d.handbackPushLanded(ctx, w, job)
				return
			}
			lastErr = err
			logf("first_push error=%q", pushErrorText(err))
		}
	}
	for i, wait := range delays {
		if !handbackPushWait(ctx, wait) {
			return
		}
		already, checkErr := handbackPushOnOrigin(ctx, job)
		if checkErr == nil && already {
			logf("attempt=%d result=already-on-origin", i+1)
			d.handbackPushLanded(ctx, w, job)
			return
		}
		if checkErr != nil && ctx.Err() == nil {
			logf("attempt=%d check_error=%q", i+1, pushErrorText(checkErr))
		}
		if err := d.pushHandbackBranch(ctx, job); err != nil {
			if ctx.Err() != nil {
				return
			}
			lastErr = err
			logf("attempt=%d error=%q", i+1, pushErrorText(err))
			continue
		}
		logf("attempt=%d result=pushed", i+1)
		d.handbackPushLanded(ctx, w, job)
		return
	}
	if ctx.Err() != nil {
		return
	}
	logf("result=failed attempts=%d error=%q", len(delays), pushErrorText(lastErr))
	d.sendHandbackPushNotice(ctx, w, job, false, len(delays))
}

func handbackPushWait(ctx context.Context, wait time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	if wait <= 0 {
		return true
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (d *Daemon) handbackPushLanded(ctx context.Context, w *worker, job handbackPushJob) {
	if !job.workerPushed {
		markDaemonPush(ctx, job.dir, job.branch, job.head)
	}
	d.sendHandbackPushNotice(ctx, w, job, true, 0)
}

// sendHandbackPushNotice sends the caller one short notice about the retried
// branch push, through the worker's session so the conversation and the
// outbox keep it. It never starts a new worker turn.
func (d *Daemon) sendHandbackPushNotice(ctx context.Context, w *worker, job handbackPushJob, ok bool, attempts int) {
	if ctx.Err() != nil {
		return
	}
	noticeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	status := protocol.StatusDone
	note := fmt.Sprintf("branch %s is on origin at %s; the remote step owner can fetch it now", job.branch, shortHash(job.head))
	if !ok {
		status = protocol.StatusFailed
		note = fmt.Sprintf("could not push branch %s at %s to origin for the remote step owner after %d retries; the remote step owner cannot fetch it",
			job.branch, shortHash(job.head), attempts)
	}
	if job.changeID != "" {
		note += "; change " + job.changeID
	}
	body := "[agent-net worker notice]\nstatus: " + status + "\nnote: " + note
	key := handbackPushNoticeKeyPrefix + w.id + ":" + job.head
	if _, err := d.sendWorkerNoticeBody(noticeCtx, w, body, "", "", key); err != nil {
		d.Logf("worker.handback_push_retry worker=%s session=%s branch=%s head=%s notice_error=%q", w.id, w.sessionID, job.branch, job.head, err.Error())
	}
}
