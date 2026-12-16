package workers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	dbworkers "github.com/niparis/agent-net/internal/db/workers"
	"github.com/niparis/agent-net/internal/protocol"
)

// WorkerSessionOwner returns the session that started a worker, from the
// worker part of its session record. The record is still there when the end
// report arrives; the run keeps the caller after the session is cleaned. A
// missing session or an older machine gives an empty owner.
func (s *Store) WorkerSessionOwner(sessionID string) (string, error) {
	raw, err := dbworkers.SessionWorkerJSON(s.db, sessionID)
	if errors.Is(err, sql.ErrNoRows) || raw == "" {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var w protocol.WorkerInfo
	if json.Unmarshal([]byte(raw), &w) != nil {
		return "", nil
	}
	return w.Owner, nil
}

// NotStarted handles a machine's report that a start never became a
// worker. The report records an event for the TUI feed. It makes a notice to
// the owner only when it names a start the gateway handed to this machine
// (Ref), and then the owner, project and harness come from the gateway's
// record, never from the report. A report without a Ref comes from an older
// machine, which tells its owner itself.
func (c *Coordinator) NotStarted(ctx context.Context, nodeID string, p protocol.WorkerNotStarted) error {
	full := p
	if len(p.Reason) > 300 {
		p.Reason = p.Reason[:300]
	}
	if p.Ref == "" {
		c.event("worker.not_started", nodeID, p.Owner, "",
			strings.TrimPrefix(c.deps.Pairs("project", p.Project, "harness", p.Harness, "reason", p.Reason), " "))
		c.logf("worker.not_started", "node", nodeID, "host", c.hostname(nodeID), "owner", p.Owner,
			"project", p.Project, "harness", p.Harness, "reason", p.Reason)
		return nil
	}
	rec, n, noticed, first, err := c.store.DeclareNotStarted(nodeID, p.Ref, c.hostname(nodeID), full.Reason)
	if err != nil {
		var rj Rejection
		if errors.As(err, &rj) {
			return err
		}
		// A storage error is the gateway's fault, not a refusal: the machine
		// may report again, and the start is still open.
		c.logf("error", "where", "worker.not_started", "err", err)
		return protocol.RetryableError{Err: err}
	}
	if rec.Ref == "" {
		c.logf("msg.refused", "node", nodeID, "where", "worker.not_started", "ref", p.Ref, "reason", "no such start on this node")
		return reject("no start of this machine has the reference %q", p.Ref)
	}
	if !first {
		return nil
	}
	c.event("worker.not_started", nodeID, rec.Owner, "",
		strings.TrimPrefix(c.deps.Pairs("project", rec.Project, "harness", rec.Harness, "reason", p.Reason), " "))
	c.logf("worker.not_started", "node", nodeID, "host", c.hostname(nodeID), "owner", rec.Owner,
		"project", rec.Project, "harness", rec.Harness, "reason", p.Reason)
	if noticed {
		c.dispatch(ctx, n)
	}
	return nil
}

// StartReport tells the owner how a start ended that its machine had
// accepted without an answer. The owner must be a session of the sending
// machine; the notice comes from agent-net, as the not-started notice does,
// and is not made for the owner's own session or a bot.
func (c *Coordinator) StartReport(ctx context.Context, nodeID string, p protocol.WorkerStartReport) error {
	began := p.Status == protocol.StartReportStarted || p.Status == protocol.StartReportStarting
	if !began && p.Status != protocol.StartReportNotStarted && p.Status != protocol.StartReportQueued {
		return reject("unknown start report status %q", p.Status)
	}
	if began && p.Body == "" {
		return reject("a %s start report needs its notice text", p.Status)
	}
	if p.Body != "" && len(p.Body) > protocol.MaxBodyBytes {
		return reject("a %s start report's notice text must be at most %d bytes", p.Status, protocol.MaxBodyBytes)
	}
	owner, ok, err := c.deps.Agent(p.Owner)
	if err != nil {
		return err
	}
	if !ok || owner.NodeID != nodeID {
		return reject("owner session %q does not belong to this node", p.Owner)
	}
	if p.Status == protocol.StartReportNotStarted {
		if err := c.store.RecordFailedStart(nodeID, p.ID, p.Owner, p.Project, p.Harness, p.Title, p.Note); err != nil {
			return protocol.RetryableError{Err: err}
		}
	}
	c.event("worker.start_report", nodeID, p.Owner, "",
		strings.TrimPrefix(c.deps.Pairs("project", p.Project, "harness", p.Harness, "status", p.Status, "note", oneLine(p.Note, maxNotStartedReason)), " "))
	if owner.Harness == "bot" || protocol.IsOwner(owner.Harness) {
		return nil
	}
	text := p.Body
	if text == "" {
		text = protocol.WorkerStartReportText(p.Status,
			oneLine(p.Project, 100), oneLine(p.Harness, 40), oneLine(p.ID, 40), notStartedReasonText(p.Note))
	}
	n, ok, err := c.store.startReportNotice(p.Owner, p.ID, text)
	if err != nil {
		return protocol.RetryableError{Err: err}
	}
	if ok {
		c.dispatch(ctx, n)
	}
	return nil
}

// DefaultRelayWait is how long the gateway waits for the owner's machine to
// send a task. It matches the 2 minutes the starting machine waits for the whole
// call, so a slow owner does not stop a running worker.
const DefaultRelayWait = 2 * time.Minute

// relayDeadline is the relay wait, overridden in tests.
func (c *Coordinator) relayDeadline() time.Duration {
	if c.deps.RelayWait != nil {
		return c.deps.RelayWait()
	}
	return DefaultRelayWait
}

// relayQueuedTask passes a queued start that has become a worker to the
// machine of its owner, which sends the task. The sending machine must hold
// the worker, and the worker must name that owner.
func (c *Coordinator) relayQueuedTask(ctx context.Context, nodeID string, p protocol.WorkerQueuedStart) error {
	w, ok, err := c.deps.Agent(p.SessionID)
	if err != nil {
		return err
	}
	if !ok || w.NodeID != nodeID || w.Worker == nil || w.Worker.Owner != p.Owner {
		return reject("session %q is not a worker of this node with that owner", p.SessionID)
	}
	// Older worker daemons did not carry a start reference. Give this relay
	// its own tracked reference before asking the owner's daemon to send it.
	syntheticRef := p.Ref == ""
	if syntheticRef {
		p.Ref = protocol.NewID("q")
	}
	if err := c.store.TrackWorkerStartDone(p.Ref, nodeID, p.Owner, p.Project, p.Harness, p.Permissions); err != nil {
		return err
	}
	if syntheticRef {
		// The old host does not know this reference, so it cannot close it on
		// failure. Abandon it unless the relay closes it successfully.
		defer c.Abandon(nodeID, p.Ref)
	}
	if err := c.store.StartSession(nodeID, p.Ref, p.SessionID); err != nil {
		return err
	}
	if p.Task != "" {
		ownerNode, err := c.deps.SessionNode(p.Owner)
		if err != nil {
			return err
		}
		target := c.conn(ownerNode)
		if target == nil {
			return reject("the machine of the owner is offline")
		}
		cctx, cancel := context.WithTimeout(ctx, c.relayDeadline())
		defer cancel()
		if _, err := target(cctx, "worker.task", p); err != nil {
			return reject("the owner's machine did not send the task: %v", err)
		}
	}
	if syntheticRef {
		return c.store.CloseStart(nodeID, p.Ref, p.SessionID)
	}
	return nil
}

// RecordAssessment serves "worker.assessment" for a worker of the machine.
func (c *Coordinator) RecordAssessment(nodeID string, p protocol.WorkerAssessment) error {
	a, ok, err := c.deps.Agent(p.SessionID)
	if err != nil {
		return err
	}
	if !ok || a.NodeID != nodeID || a.Worker == nil {
		return reject("session %q is not a worker of this node", p.SessionID)
	}
	if err := c.store.RecordWorkerAssessment(p); err != nil {
		return err
	}
	return nil
}

// RunState serves "worker.run_state".
func (c *Coordinator) RunState(nodeID string, p protocol.WorkerRunState) error {
	if p.RunGeneration <= 0 {
		return reject("worker run needs a positive generation")
	}
	if p.Ended {
		return c.deps.SetWorkerSessionEnded(nodeID, p.Session, p.RunGeneration)
	}
	// A stopped worker never runs again: its machine's resume fails here,
	// before it starts the harness.
	if stopped, err := c.stopped(p.Session); err != nil {
		return err
	} else if stopped {
		return stoppedWorkerReason(p.Session)
	}
	return c.deps.SetWorkerRunActive(nodeID, p.Session, p.RunGeneration)
}

// WorkerStopped serves "worker.stopped": the end of a worker's run.
func (c *Coordinator) WorkerStopped(ctx context.Context, nodeID string, p protocol.WorkerStopped) error {
	owner, err := c.deps.SessionNode(p.SessionID)
	if err != nil {
		return err
	}
	if owner != nodeID {
		return reject("session %q does not belong to this node", p.SessionID)
	}
	if p.RunGeneration != 0 {
		current, err := c.store.WorkerRunGeneration(p.SessionID, nodeID)
		if err != nil {
			return err
		}
		if current != p.RunGeneration {
			c.logf("worker.stale_end", "node", nodeID, "session", p.SessionID, "generation", p.RunGeneration, "current", current)
			return nil
		}
	}
	// The run feeds the model track record (decision 0022).
	if p.Reason == protocol.StopRunFailed && p.Model != "" && protocol.HarnessToolDenial(p.Failure) {
		// The run ended on a refused tool action, so a retry on the same
		// harness and model would end the same way. Record it like a
		// model failure; a path in the denial text must not read as an auth error.
		if err := c.deps.RecordModelFailure(nodeID, p.Harness, p.Model); err != nil {
			return err
		}
	}
	if p.Reason == protocol.StopModelFails && p.Model != "" {
		if protocol.ModelUnavailable(p.Failure) {
			c.store.MarkModelUnavailable(nodeID, p.Harness, p.Model, p.Failure)
		}
		var err error
		if protocol.ModelAuthFailure(p.Failure) {
			err = c.deps.RecordModelAuthFailure(nodeID, p.Harness, p.Model)
		} else if protocol.WorkerOutcomeDetail(p.Reason, p.Status, p.Complete, p.Failure) != protocol.OutcomeInfra {
			err = c.deps.RecordModelFailure(nodeID, p.Harness, p.Model, p.Failure)
		}
		if err != nil {
			return err
		}
	}
	// A run that reports its provider account out of quota blocks the window
	// its model draws on, on this machine, until the reset the provider named,
	// so the next start does not fail the same way minutes later. A model that
	// no window serves blocks the whole provider.
	var learnedBlock *protocol.QuotaBlock
	if provider, wait, ok := protocol.AccountQuotaBlockAt(p.Harness, p.Model, p.Failure, c.now()); ok {
		until := c.now().Add(wait)
		block := protocol.QuotaBlock{Provider: provider, Until: until}
		if w, ok := protocol.QuotaBlockWindowFor(c.deps.LastQuotas(nodeID), provider, p.Model, until); ok {
			block.WindowID, block.WindowLabel = w.ID, w.Label
		}
		if err := c.deps.RecordQuotaBlock(nodeID, block, p.Failure); err != nil {
			return err
		}
		learnedBlock = &block
		c.logf("quota.blocked", "node", nodeID, "provider", provider, "window", block.WindowID, "until", until.UTC().Format(time.RFC3339), "session", p.SessionID)
	}
	end := c.now().Unix()
	runSeconds := int64(0)
	if p.StartedAt > 0 && end > p.StartedAt {
		runSeconds = end - p.StartedAt
	}
	caller, err := c.store.WorkerSessionOwner(p.SessionID)
	if err != nil {
		return err
	}
	difficulty := p.DifficultyAsked
	if difficulty == "" {
		difficulty = p.DifficultyUsed
	}
	if difficulty == "" {
		difficulty = "normal"
	}
	run := protocol.WorkerRun{RunGeneration: p.RunGeneration, NodeID: nodeID, SessionID: p.SessionID, Harness: p.Harness, Model: p.Model,
		Complete: p.Complete, Evidence: p.Evidence, Outcome: protocol.WorkerOutcomeDetail(p.Reason, p.Status, p.Complete, p.Failure), StartedAt: p.StartedAt, EndedAt: end,
		RunSeconds: runSeconds, Continue: p.ContinueRun, Fix: p.FixRun, AutoContinue: p.AutoContinueRun, Caller: caller, CallerSessionID: caller, Difficulty: difficulty, DifficultyUsed: p.DifficultyUsed, Touches: p.Touches, TaskID: p.TaskID, Midrun: p.MidrunRun,
		Cause: protocol.WorkerRunCause(p.Reason, p.Failure)}
	if err := c.store.RecordWorkerRun(run); err != nil {
		return err
	}
	c.WakeQueue()
	// The pick that chose this run's model keeps what the run used and its
	// provider's windows at the end (decision 0191).
	c.RecordPickRunEnd(nodeID, run)
	// A quota failure teaches the size of the provider's quota window: the
	// tokens its workers used before it (decision 0144). The run is
	// recorded, so its own tokens count.
	if learnedBlock != nil {
		if err := c.store.LearnQuotaBudget(learnedBlock.Provider, c.now(), learnedBlock.Until); err != nil {
			c.logf("quota.budget_error", "provider", learnedBlock.Provider, "error", err)
		}
	}
	if err := c.deps.SetSessionWorkerRework(nodeID, p.SessionID, p.Continue, p.Fix, p.DifficultyAsked, p.DifficultyUsed, p.AutoContinue); err != nil {
		return err
	}
	if p.Status == protocol.StatusDone && p.Model != "" && (p.Evidence == nil || !p.Evidence.EarlyQuit) {
		if err := c.deps.RecordModelSuccess(nodeID, p.Harness, p.Model); err != nil {
			return err
		}
	}
	// The worker has ended: it leaves the worker list, and its record stays
	// (offline) only for a follow-up that starts it again.
	if err := c.deps.SetWorkerSessionEnded(nodeID, p.SessionID, p.RunGeneration); err != nil {
		return err
	}
	detail := strings.TrimPrefix(c.deps.Pairs("reason", p.Reason, "harness", p.Harness, "project", p.Project, "model", p.Model), " ")
	c.event("worker.stopped", nodeID, p.SessionID, "", detail)
	c.logf("worker.stopped", "node", nodeID, "host", c.hostname(nodeID), "session", p.SessionID,
		"worker", p.WorkerID, "reason", p.Reason, "harness", p.Harness, "project", p.Project)
	return nil
}

// QueuedStart serves "worker.queued_start": a start that waited on the
// machine has become a worker.
func (c *Coordinator) QueuedStart(ctx context.Context, nodeID string, p protocol.WorkerQueuedStart) error {
	// A reference must belong to this machine, this owner and this worker.
	alreadyClosed, err := c.store.VerifyStart(nodeID, p.Ref, p.Owner, p.SessionID)
	if err != nil {
		return err
	}
	if alreadyClosed {
		return nil
	}
	won, err := c.store.ClaimStart(nodeID, p.Ref)
	if err != nil {
		return err
	}
	if !won {
		// Another call claimed the start between the check and this claim,
		// or closed it. Either way this call changed nothing, so ask for
		// it again: the retry sees the closed start and succeeds without a
		// second task, or claims it if the other call failed.
		return protocol.RetryableError{Err: reject("start %s is not open yet", p.Ref)}
	}
	claimed := true
	defer func() {
		if claimed {
			_ = c.store.UnclaimStart(nodeID, p.Ref)
		}
	}()
	if err := c.relayQueuedTask(ctx, nodeID, p); err != nil {
		return err
	}
	claimed = false
	// The task was sent: the start is closed, and no one can say it never began.
	if err := c.store.CloseStart(nodeID, p.Ref, p.SessionID); err != nil {
		c.logf("error", "where", "close start", "err", err)
	}
	c.event("worker.started", nodeID, p.SessionID, "", strings.TrimPrefix(c.deps.Pairs("project", p.Project, "harness", p.Harness, "owner", p.Owner, "branch", p.Branch), " "))
	return nil
}

// Cleanup serves "worker.cleanup".
func (c *Coordinator) Cleanup(ctx context.Context, nodeID string, p protocol.WorkerCleanup) (map[string]any, error) {
	n, err := c.deps.CleanWorkers(nodeID, time.Duration(p.MaxAgeSeconds)*time.Second, p.Running)
	if err != nil {
		return nil, err
	}
	if n > 0 {
		c.logf("worker.cleaned", "node", nodeID, "host", c.hostname(nodeID), "workers", n)
	}
	if p.WorktreesDir != "" {
		ghosts, err := c.deps.CleanWorktreeSessions(nodeID, p.WorktreesDir)
		if err != nil {
			return nil, err
		}
		if ghosts > 0 {
			c.logf("worker.ghosts.cleaned", "node", nodeID, "host", c.hostname(nodeID), "sessions", ghosts)
			// A deleted merger session frees its tasks; tell the caller now.
			c.ghostsCleaned(ctx)
		}
	}
	return map[string]any{"cleaned": n}, nil
}

// WorkerRunGeneration is the run a worker's session has on that machine.
func (s *Store) WorkerRunGeneration(sessionID, nodeID string) (int, error) {
	return dbworkers.WorkerRunGeneration(s.db, sessionID, nodeID)
}
