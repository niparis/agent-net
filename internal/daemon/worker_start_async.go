package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// workerStartAnswerBudget is how long worker_start waits for the whole start
// before it answers "accepted" and lets the judge and the launch go on in the
// background. The harness MCP client of the caller gives up after 10 s (Pi),
// and agent-net cannot raise that for every harness.
const workerStartAnswerBudget = 5 * time.Second

type phasesKey struct{}

// answerEarlyKey marks a worker_start call from an agent, which may be
// answered "accepted" while the start goes on.
type answerEarlyKey struct{}

type startNoticeIDKey struct{}

// callPhases records how long each part of one call took, for the slow log.
type callPhases struct {
	mu    sync.Mutex
	order []string
	ms    map[string]int64
	extra map[string]string
}

// phasesOf is the recorder of the call that ctx belongs to. A context without
// one gets a recorder that nothing reads.
func phasesOf(ctx context.Context) *callPhases {
	if ph, ok := ctx.Value(phasesKey{}).(*callPhases); ok {
		return ph
	}
	return &callPhases{}
}

// begin starts timing a part and returns the function that ends it. A part
// that is timed twice adds up.
func (p *callPhases) begin(name string) func() {
	started := time.Now()
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.ms == nil {
			p.ms = map[string]int64{}
		}
		if _, ok := p.ms[name]; !ok {
			p.order = append(p.order, name)
		}
		p.ms[name] += time.Since(started).Milliseconds()
	}
}

// note adds detail that another part reported, such as the gateway's own
// split of its time, to the named part.
func (p *callPhases) note(name, detail string) {
	if detail == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.extra == nil {
		p.extra = map[string]string{}
	}
	p.extra[name] = detail
}

// String is "validate=1 precheck=5 judge=30123 gateway=80(picker=12 brief_repo=3 launch=40)".
func (p *callPhases) String() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var parts []string
	for _, name := range p.order {
		part := fmt.Sprintf("%s=%d", name, p.ms[name])
		if detail := p.extra[name]; detail != "" {
			part += "(" + detail + ")"
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, " ")
}

// precheckWorkerStart asks the gateway for the checks of a start that need no
// judge, so that a start that cannot run is refused at once, with the reason
// and the picker's alternative, and not after the judge.
func (d *Daemon) precheckWorkerStart(ctx context.Context, frame protocol.WorkerStartFrame) error {
	cctx := withCallWait(ctx, 10*time.Second)
	_, err := d.call(cctx, "worker.precheck", frame)
	return err
}

type startOutcome struct {
	res *protocol.WorkerStartResult
	err error
}

// startWithinBudget runs a start and answers within the budget. When the
// start is done in time the caller gets its normal answer. When it is not, the
// caller gets "accepted" with a start id, and the end of the start reaches the
// caller as a notice only when the worker did not start.
func (d *Daemon) startWithinBudget(ctx context.Context, caller string, p protocol.WorkerStartRequest, ph *callPhases, run func(context.Context) (*protocol.WorkerStartResult, error)) (result *protocol.WorkerStartResult, err error) {
	budget := workerStartAnswerBudget
	if d.cfg.testStartBudget > 0 {
		budget = d.cfg.testStartBudget
	}
	id := protocol.NewID("a")
	runCtx, cancelRun := context.WithCancel(d.ctoCtx)
	// Tracked from the first moment, so that a cancel cannot come between the
	// answer and the launch.
	d.trackStart(id, &acceptedStart{Caller: caller, Project: p.Project, Harness: p.Harness, Model: p.Model,
		Title: protocol.WorkerTitle(p.Title, p.BriefText(), ""), At: time.Now().Unix(), cancel: cancelRun})
	began := time.Now()
	var mu sync.Mutex
	detached := false
	defer func() {
		if detached {
			return
		}
		// A fast answer may leave the launch running too. A notice from an older
		// launching machine carries this reference, so it must resolve just like
		// an accepted one.
		if err == nil && result != nil && result.Status == "starting" {
			d.settleAccepted(id, result, nil)
		} else {
			d.forgetStart(id)
		}
	}()
	done := make(chan startOutcome, 1)
	d.goBackground(func() {
		// The start outlives the request: the caller may already have its
		// answer, or have gone.
		defer cancelRun()
		res, err := run(context.WithValue(runCtx, startNoticeIDKey{}, id))
		d.slowCall("worker_start.background", began, ph)
		mu.Lock()
		if !detached {
			done <- startOutcome{res, err}
			mu.Unlock()
			return
		}
		mu.Unlock()
		d.settleAccepted(id, res, err)
		d.reportAcceptedStart(id, caller, p, res, err)
	})
	timer := time.NewTimer(budget)
	defer timer.Stop()
	var ctxErr error
	select {
	case o := <-done:
		return o.res, o.err
	case <-timer.C:
	case <-ctx.Done():
		ctxErr = ctx.Err()
	}
	mu.Lock()
	select {
	case o := <-done:
		mu.Unlock()
		return o.res, o.err
	default:
	}
	// Recorded under mu, before the background start can see detached, so
	// that its outcome is never lost.
	detached = true
	d.noteAccepted(id)
	// If the daemon stops before the start ends, the caller still hears of it.
	// Held under mu, so the end of the start cannot be overwritten by it.
	d.holdAcceptedStart(id, caller, p)
	mu.Unlock()
	d.Logf("worker.accepted start=%s project=%s harness=%s model=%s after=%dms", id, p.Project, p.Harness, p.Model, time.Since(began).Milliseconds())
	if ctxErr != nil {
		return nil, ctxErr
	}
	return &protocol.WorkerStartResult{Status: "accepted", StartID: id, Project: p.Project, Harness: p.Harness, Model: p.Model,
		Note: "the start is accepted: the difficulty judge and the launch go on in the background. A worker notice arrives in your inbox when the worker finishes, blocks or fails to start. agent_workers_find shows it as judging, queued, running or failed, and agent_worker_stop with this start id cancels it. Do not start it again."}, nil
}

// reportAcceptedStart tells the caller when an accepted start did not start. A
// start that began or waits in the queue sends nothing: the caller hears from
// the worker when it finishes or blocks.
func (d *Daemon) reportAcceptedStart(id, caller string, p protocol.WorkerStartRequest, res *protocol.WorkerStartResult, err error) {
	if err == nil || errors.Is(err, errStartCancelled) {
		// Retire this daemon's restart fallback: it says the start was lost.
		d.st.dropStartOutcome(startReportOutcomeKey(id))
		return
	}
	ctx, cancel := context.WithTimeout(d.ctoCtx, 30*time.Second)
	defer cancel()
	d.Logf("worker.not_started start=%s project=%s harness=%s reason=%q", id, p.Project, p.Harness, err.Error())
	d.startReport(ctx, protocol.WorkerStartReport{ID: id, Owner: caller, Project: p.Project, Harness: p.Harness, Status: protocol.StartReportNotStarted, Note: err.Error(), Title: protocol.WorkerTitle(p.Title, p.BriefText(), "")})
}

// startReport sends the gateway the end of an accepted start, which makes the
// notice to the caller. A gateway that does not know the frame cannot. The
// report is kept until the gateway has taken it (start_outcome.go).
func (d *Daemon) startReport(ctx context.Context, r protocol.WorkerStartReport) {
	d.reportStartOutcome(ctx, startReportOutcomeKey(r.ID), outcomeStartReport, r)
}

// acceptedStart is what the daemon that took an accepted start knows of it, so
// that agent_workers_find can list it and agent_worker_stop can act on the
// start id the caller was given. Settled is false while the judge or the launch
// runs. A settled start is queued (Queue names it), has a worker (Session), was
// cancelled, or did not start (Failed says why).
type acceptedStart struct {
	Caller, Project, Harness, Model, Title string
	// At is when it was asked for, or when it failed.
	At int64

	Queue, Session, Failed string
	// Listed is set once the caller holds the start id.
	Listed, Settled bool
	// Launching is set once the gateway was asked to launch: from then on a
	// cancel takes back what the launch made.
	Launching, Cancelled bool
	cancel               context.CancelFunc // ends the judge of a cancelled start
}

var errStartCancelled = errors.New("the start was cancelled")

func (d *Daemon) trackStart(id string, e *acceptedStart) {
	d.acceptedMu.Lock()
	defer d.acceptedMu.Unlock()
	if d.accepted == nil {
		d.accepted = map[string]*acceptedStart{}
	}
	d.accepted[id] = e
}

// forgetStart drops a start that was answered in full, so nobody holds its id.
func (d *Daemon) forgetStart(id string) {
	d.acceptedMu.Lock()
	defer d.acceptedMu.Unlock()
	delete(d.accepted, id)
}

// noteAccepted records that the caller holds the start id. It is called before
// the answer goes out, so a stop that follows the answer finds the start.
func (d *Daemon) noteAccepted(id string) {
	d.acceptedMu.Lock()
	defer d.acceptedMu.Unlock()
	if e := d.accepted[id]; e != nil {
		e.Listed = true
	}
}

// beginLaunch marks that the gateway is about to be asked to launch. It is
// false for a cancelled start, which must not be launched.
func (d *Daemon) beginLaunch(id string) bool {
	d.acceptedMu.Lock()
	defer d.acceptedMu.Unlock()
	e := d.accepted[id]
	if e == nil {
		return true
	}
	e.Launching = !e.Cancelled
	return e.Launching
}

// landStart records what the gateway made of a launch, and tells whether the
// start was cancelled meanwhile. A later stop acts on what is recorded here.
func (d *Daemon) landStart(id, queue, session string) (cancelled bool) {
	d.acceptedMu.Lock()
	defer d.acceptedMu.Unlock()
	e := d.accepted[id]
	if e == nil {
		return false
	}
	e.Queue, e.Session = queue, session
	if e.Cancelled && session != "" {
		d.holdBackTaskLocked(session)
	}
	return e.Cancelled
}

// holdBackTaskLocked makes this machine refuse the task of a cancelled start's
// worker. The caller holds acceptedMu.
func (d *Daemon) holdBackTaskLocked(session string) {
	if d.cancelledSessions == nil {
		d.cancelledSessions = map[string]bool{}
	}
	d.cancelledSessions[session] = true
}

func (d *Daemon) taskHeldBack(session string) bool {
	d.acceptedMu.Lock()
	defer d.acceptedMu.Unlock()
	return d.cancelledSessions[session]
}

// cancelStartingWorker cancels a start the gateway could not stop because its
// worker is still being checked out, so it is not a session there yet. This
// machine sends the task of its callers' starts: it holds the task back, and
// the worker's machine then ends the worker.
func (d *Daemon) cancelStartingWorker(ctx context.Context, requester, session, target string) (res protocol.WorkerStopResult, ok bool) {
	held, err := decodeReply[protocol.PendingStarts](d.call(ctx, protocol.FrameQueryStarts, struct{}{}))
	if err != nil {
		return res, false
	}
	for _, s := range held.Starts {
		if s.State != protocol.StartStarting || (s.ID != target && s.SessionID != target) {
			continue
		}
		local := d.sessionByID(s.Owner) != nil || s.Owner == d.ctoSessionID()
		if !local || (requester != s.Owner && requester != d.ownerSessionID() && requester != d.ctoSessionID()) {
			return res, false
		}
		d.acceptedMu.Lock()
		defer d.acceptedMu.Unlock()
		if _, e := d.startOfLocked(s); e != nil {
			e.Cancelled = true
		}
		d.holdBackTaskLocked(s.SessionID)
		return protocol.WorkerStopResult{Session: session, Stopped: true, Pending: true,
			Note: "the worker is still starting: it gets no task, and its machine ends it"}, true
	}
	return res, false
}

// takeBackStart stops what a cancelled start's launch made.
func (d *Daemon) takeBackStart(ctx context.Context, caller, target string) {
	if _, err := d.call(withCallWait(ctx, 30*time.Second), "worker.stop", protocol.WorkerStopFrame{Session: target, Requester: caller}); err != nil {
		// The worker stays in the list, where it can be stopped again.
		d.Logf("worker.cancel_stop_refused target=%s reason=%q", target, err.Error())
	}
}

// cancelStart is agent_worker_stop for a start id that has nothing to stop yet.
// handled is false when the start has a queued start or a worker to act on.
func (d *Daemon) cancelStart(requester, id string) (res protocol.WorkerStopResult, handled bool, err error) {
	person, cto := d.ownerSessionID(), d.ctoSessionID()
	judging := false
	defer func() {
		// The report of a restart must not say that a cancelled start was lost.
		// It is dropped after the lock is released.
		if judging {
			d.st.dropStartOutcome(startReportOutcomeKey(id))
		}
	}()
	d.acceptedMu.Lock()
	defer d.acceptedMu.Unlock()
	e := d.accepted[id]
	if e == nil || !e.Listed {
		return res, false, nil
	}
	res = protocol.WorkerStopResult{Session: id, Stopped: true}
	if !e.Cancelled && (e.Settled || e.Queue != "" || e.Session != "") {
		return res, false, nil
	}
	if requester != e.Caller && requester != person && requester != cto {
		return res, true, errors.New("only the worker's owner or the person at the command line can stop it")
	}
	if e.Cancelled {
		return res, true, nil
	}
	e.Cancelled = true
	if e.Launching {
		res.Pending = true
		res.Note = "the launch is under way: whatever it starts is stopped as soon as the machine answers"
		return res, true, nil
	}
	e.cancel()
	judging = true
	return res, true, nil
}

// settleAccepted records how an accepted start ended.
func (d *Daemon) settleAccepted(id string, res *protocol.WorkerStartResult, err error) {
	d.acceptedMu.Lock()
	defer d.acceptedMu.Unlock()
	e := d.accepted[id]
	if e == nil {
		return
	}
	e.Settled = true
	switch {
	case e.Cancelled:
		// What it made is kept, to match the gateway's record of it.
	case err != nil:
		e.Queue, e.Session, e.Failed, e.At = "", "", err.Error(), time.Now().Unix()
	case res.Status == "queued":
		// The queued start may have begun already.
		if e.Session == "" {
			e.Queue = res.QueueID
		}
	default:
		e.Session = res.SessionID
	}
}

// queuedStartBegan moves the accepted start that waited under the queue id to
// the worker it became. The machine of the owner sends that task, so this
// daemon sees it.
func (d *Daemon) queuedStartBegan(queue, session string) {
	if queue == "" {
		return
	}
	d.acceptedMu.Lock()
	defer d.acceptedMu.Unlock()
	for _, e := range d.accepted {
		if e.Queue == queue {
			e.Queue, e.Session = "", session
		}
	}
}

// startTarget is the id that agent_worker_stop acts on for id. A start id the
// caller was given stands for its queued start, or for the worker it became.
func (d *Daemon) startTarget(id string) (string, error) {
	if !protocol.IsStartID(id) {
		return id, nil
	}
	d.acceptedMu.Lock()
	e, ok := d.accepted[id]
	var st acceptedStart
	if ok {
		st = *e
	}
	d.acceptedMu.Unlock()
	switch {
	case ok && st.Cancelled:
		return "", fmt.Errorf("start %s was cancelled", id)
	case ok && st.Session != "":
		return st.Session, nil
	case ok && st.Queue != "":
		return st.Queue, nil
	case ok && !st.Settled:
		return "", fmt.Errorf("start %s is still being judged or launched: try again once agent_workers_find shows it queued or running", id)
	case ok:
		return "", fmt.Errorf("start %s did not start, so there is nothing to stop", id)
	}
	return "", fmt.Errorf("%s is a start id this daemon does not track: it was given by an earlier run of this daemon, or it never existed. Use the queue id (q_...) or the worker's session id from agent_workers_find", id)
}

// pendingStarts lists the starts without a worker: the ones this daemon is
// judging or saw fail, and the queued and failed ones the gateway holds. A
// gateway that cannot be asked does not fail the call: the list of workers
// must not depend on this read.
func (d *Daemon) pendingStarts(ctx context.Context) protocol.PendingStarts {
	held, err := decodeReply[protocol.PendingStarts](d.call(ctx, protocol.FrameQueryStarts, struct{}{}))
	out := protocol.PendingStarts{Starts: []protocol.PendingStart{}}
	// A gateway that does not know the frame holds nothing to add.
	if err != nil && !strings.Contains(err.Error(), "unknown frame type") {
		out.Unread, held.Starts = err.Error(), nil
	}
	d.acceptedMu.Lock()
	defer d.acceptedMu.Unlock()
	seen := map[string]bool{}
	for _, s := range held.Starts {
		if d.cancelledSessions[s.SessionID] {
			continue
		}
		id, e := d.startOfLocked(s)
		switch {
		case e != nil && e.Cancelled:
			continue
		case e != nil:
			s.ID, seen[id] = id, true
		case s.State == protocol.StartStarting:
			// A start answered in full gave the caller its session id.
			s.ID = s.SessionID
		}
		out.Starts = append(out.Starts, s)
	}
	for id, e := range d.accepted {
		if !e.Listed || e.Cancelled || seen[id] {
			continue
		}
		s := protocol.PendingStart{ID: id, SessionID: e.Session, Owner: e.Caller, Project: e.Project, Harness: e.Harness,
			Model: e.Model, Title: e.Title, At: e.At}
		switch {
		case e.Failed != "":
			s.State, s.Reason = protocol.StartFailed, e.Failed
		case !e.Settled && e.Queue == "" && e.Session == "":
			s.State = protocol.StartJudging
		default:
			continue
		}
		out.Starts = append(out.Starts, s)
	}
	return out
}

// startOfLocked finds the accepted start a gateway record is about. The caller
// holds acceptedMu.
func (d *Daemon) startOfLocked(s protocol.PendingStart) (string, *acceptedStart) {
	for id, e := range d.accepted {
		if e.Listed && (s.ID == id || s.StartID == id || s.ID == e.Queue || (s.SessionID != "" && s.SessionID == e.Session)) {
			return id, e
		}
	}
	return "", nil
}
