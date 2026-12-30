package workers

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/model"
	"github.com/niparis/agent-net/internal/protocol"
)

// ResumeEndedWorker starts again the worker whose session this is, when its
// owner sends it a message. An ended worker is offline and still flagged as a
// worker; its record names the owner. Anyone else gets a clear refusal, as for
// an offline session. The machine decides whether its harness can resume.
// When the machine has no room, the restart waits at the gateway and the
// queue reason comes back with no error.
//
// The machine can take long to start a harness. The send waits for it only
// for the answer grace (Options.ResumeAnswerWait). When the start is still
// running by then, the third result is a channel with its outcome and the
// caller stores the message and settles the outcome later (settleResume).
func (c *Coordinator) ResumeEndedWorker(ctx context.Context, nodeID string, p protocol.MsgSend) (string, <-chan ResumeResult, error) {
	if p.Ack || p.Type == protocol.TypeAck {
		return "", nil, nil
	}
	if waits, err := c.ResumeIsQueued(p.Recipient); err != nil {
		return "", nil, err
	} else if waits {
		return "the worker already waits for a machine with room; it gets the message when it starts", nil, nil
	}
	a, ok, err := c.deps.WorkerForContinue(p.Recipient, p.Sender)
	if err != nil || !ok || a.Worker == nil || a.SessionID != p.Recipient {
		return "", nil, err
	}
	if stopped, err := c.stopped(p.Recipient); err != nil {
		return "", nil, err
	} else if stopped {
		return "", nil, stoppedWorkerReason(p.Recipient)
	}
	// The caller of the worker, or a live session of its Agent while the caller
	// is gone, may start it again (decision 0250).
	stands, err := c.deps.WorkerCallerStands(a.Worker.Owner, p.Sender)
	if err != nil {
		return "", nil, err
	}
	if a.Online && !stands {
		return "", nil, nil
	}
	if !stands {
		return "", nil, reject("worker %s has ended, and only the session that started it, or a live session of its agent, can start it again", p.Recipient)
	}
	// A resumed worker keeps its model, so the same-model row of the one gate
	// decides whether it can run now (decision 0162).
	if why := c.resumeRefusal(a); why != "" {
		c.logf("worker.resume_refused_quota", "node", a.NodeID, "host", a.Hostname, "session", p.Recipient, "reason", why)
		return "", nil, reject("worker %s was not started again: %s. Start a new worker on the same branch with agent_worker_start and base set to that branch, so the picker chooses another model", p.Recipient, why)
	}
	target := c.conn(a.NodeID)
	if target == nil {
		return "", nil, reject("machine %s is offline, so worker %s cannot be started again", a.Hostname, p.Recipient)
	}
	// Keep the activation for older daemons, which cannot announce a run.
	// New daemons fence the old run before registering the resumed harness.
	if err := c.deps.SetWorkerRunActive(a.NodeID, p.Recipient); err != nil {
		return "", nil, err
	}
	c.resumesMu.Lock()
	if c.resumes == nil {
		c.resumes = make(map[string]int)
	}
	c.resumes[p.Recipient]++
	c.resumesMu.Unlock()
	finishResume := func() {
		c.resumesMu.Lock()
		c.resumes[p.Recipient]--
		if c.resumes[p.Recipient] == 0 {
			delete(c.resumes, p.Recipient)
		}
		c.resumesMu.Unlock()
	}
	done := make(chan ResumeResult, 1)
	// The start goes on after this send has answered, so it has its own wait.
	if !c.goBackground(func(bctx context.Context) {
		defer finishResume()
		ans, err := c.callWorkerResume(bctx, nodeID, target, a, protocol.WorkerStartFrame{Owner: p.Sender, Resume: true, After: p.Recipient,
			WorkerStartRequest: protocol.WorkerStartRequest{Continue: p.Recipient, Project: a.Worker.Project, Harness: a.Harness}})
		done <- ResumeResult{ans.Reason, err}
	}) {
		finishResume()
		return "", nil, reject("the gateway is stopping, so worker %s cannot be started again", p.Recipient)
	}
	timer := time.NewTimer(c.resumeAnswerWait())
	defer timer.Stop()
	select {
	case r := <-done:
		return r.note, nil, r.err
	case <-timer.C:
		return "", done, nil
	}
}

// ResumeResult is how a worker's start ended.
type ResumeResult struct {
	note string
	err  error
}

func (c *Coordinator) resumeAnswerWait() time.Duration {
	if c.deps.ResumeAnswerWait != nil {
		if d := c.deps.ResumeAnswerWait(); d > 0 {
			return d
		}
	}
	return 3 * time.Second
}

// SettleResume ends a send that answered before its worker was up. A start that
// failed takes the stored message back and tells the sender, as a refused send
// would have done.
func (c *Coordinator) SettleResume(ctx context.Context, p protocol.MsgSend, messageID string, done <-chan ResumeResult) {
	r := <-done
	if r.err == nil {
		return
	}
	if _, err := c.deps.Withdraw(messageID, p.Sender); err != nil {
		c.logf("worker.resume_withdraw_failed", "session", p.Recipient, "message", messageID, "reason", err)
	}
	c.NotifyResumeRefusal(ctx, p, r.err)
}

// callWorkerResume asks the worker's machine to start it again and records how
// that went. p is the restart as the queue keeps it, for a machine with no
// room.
func (c *Coordinator) callWorkerResume(ctx context.Context, nodeID string, target NodeCall, a protocol.AgentView, p protocol.WorkerStartFrame) (protocol.WorkerStartAnswer, error) {
	var none protocol.WorkerStartAnswer
	cctx, cancel := context.WithTimeout(ctx, launchWait)
	defer cancel()
	// Only an ended worker takes a new slot.
	if !a.Online {
		defer c.launching(ctx, a.NodeID)()
	}
	raw, err := target(cctx, "worker.resume", protocol.WorkerResume{Session: p.Continue, Requester: p.Owner})
	if err != nil {
		c.deps.SetWorkerSessionEnded(a.NodeID, p.Continue, a.Worker.RunGeneration)
		// The machine does not have a record it can resume. Do not keep showing
		// it as a worker that could start again.
		c.logf("worker.resume_failed", "node", a.NodeID, "host", a.Hostname, "session", p.Continue, "reason", err)
		return none, reject("worker %s cannot be started again: %v", p.Continue, err)
	}
	var res protocol.WorkerResumeResult
	_ = json.Unmarshal(raw, &res)
	if res.NoRoom {
		if err := c.deps.SetWorkerSessionEnded(a.NodeID, p.Continue, a.Worker.RunGeneration); err != nil {
			return none, err
		}
		return c.EnqueueWorker(ctx, nodeID, p)
	}
	if res.Queued {
		// An older machine queued the restart itself.
		startRef := res.QueueID
		if startRef == "" {
			startRef = protocol.NewID("q")
		}
		_ = c.store.TrackWorkerStartDone(startRef, a.NodeID, p.Owner, a.Worker.Project, a.Harness, a.Worker.Permissions)
		_ = c.store.StartSession(a.NodeID, startRef, p.Continue)
		c.event("worker.queued", a.NodeID, p.Owner, "",
			strings.TrimPrefix(c.deps.Pairs("project", a.Worker.Project, "harness", a.Harness, "owner", p.Owner,
				"queue", res.QueueID, "position", fmt.Sprint(res.Position)), " "))
		c.logf("worker.queued", "node", a.NodeID, "host", a.Hostname, "queue", res.QueueID,
			"project", a.Worker.Project, "harness", a.Harness, "session", p.Continue, "owner", p.Owner, "position", res.Position,
			"reason", res.Reason)
		return protocol.WorkerStartAnswer{Queued: true, Reason: res.Reason}, nil
	}
	// A session that stood for the caller now owns the worker, so its hand-back
	// and its messages go to it.
	if p.Owner != a.Worker.Owner {
		if err := c.deps.MoveWorkerCaller(p.Continue, p.Owner); err != nil {
			c.logf("worker.resume_caller_failed", "session", p.Continue, "owner", p.Owner, "reason", err)
		}
	}
	c.logf("worker.resumed", "node", a.NodeID, "host", a.Hostname, "session", p.Continue, "owner", p.Owner)
	return protocol.WorkerStartAnswer{SessionID: p.Continue, NodeID: a.NodeID, Hostname: a.Hostname, Project: a.Worker.Project, Harness: a.Harness, Model: a.Model, OSSandbox: res.OSSandbox}, nil
}

// resumeRefusal says why an ended worker's harness and model cannot run now.
// It asks the same gate a continue asks, with the locked checks on and every
// optional step off. It is "" when the worker may start again.
func (c *Coordinator) resumeRefusal(a protocol.AgentView) string {
	_, harness, resumedModel, _, err := c.store.WorkerSessionFacts(a.SessionID)
	if err != nil {
		return ""
	}
	if harness == "" {
		harness = a.Harness
	}
	// The machine resumes the harness on the model of its own record: the
	// model of the worker's last run.
	if resumedModel, err = c.store.WorkerRunModel(a.SessionID, resumedModel); err != nil {
		return ""
	}
	quotas := c.ownerQuotas(a.NodeID)
	floors, err := c.store.WorkerFloors()
	if err != nil {
		return ""
	}
	info, err := c.deps.NodesInfo()
	if err != nil {
		return ""
	}
	var node *protocol.NodeView
	for i := range info.Nodes {
		if info.Nodes[i].NodeID == a.NodeID {
			node = &info.Nodes[i]
			break
		}
	}
	scores, err := c.store.Scores()
	if err != nil {
		return ""
	}
	chosen, gerr := c.Choose(ChooseRequest{
		Purpose:    model.PurposeContinueOrResume,
		Node:       withHarnessInstalled(node, harness),
		Candidates: []protocol.WorkerModelCandidate{{Name: harness + " " + resumedModel, Harness: harness, Model: resumedModel}},
		Quotas:     quotas,
		Floors:     floors,
		Scores:     scores,
	})
	if gerr == nil {
		return ""
	}
	why := joinModelNote(skipNotes(chosen.Skips))
	if why == "" {
		why = gerr.Error()
	}
	return why
}

// NotifyResumeRefusal reports a failed restart even when the original send
// was queued while its sender was disconnected from the gateway.
func (c *Coordinator) NotifyResumeRefusal(ctx context.Context, p protocol.MsgSend, reason error) {
	if p.Ack || p.Type == protocol.TypeAck {
		return
	}
	a, ok, err := c.deps.Agent(p.Recipient)
	if err != nil || !ok || a.Worker == nil {
		return
	}
	if stands, err := c.deps.WorkerCallerStands(a.Worker.Owner, p.Sender); err != nil || !stands {
		return
	}
	c.noteUndelivered(ctx, p.Recipient, p.Sender, p.IdempotencyKey, p.Body, reason)
}
