package workers

import (
	"context"
	"encoding/json"

	"github.com/niparis/agent-net/internal/protocol"
)

// StartRequestAndSession reads the kept request of a tracked start and the
// worker session it opened.
func (s *Store) StartRequestAndSession(ref string) (raw, session string, err error) {
	err = s.db.QueryRow(`SELECT request, session_id FROM worker_starts WHERE ref=?`, ref).Scan(&raw, &session)
	return raw, session, err
}

// ModelUnavailable serves "worker.model_unavailable": an automatic start
// failed at launch because the machine could not run its model. The model is
// marked unavailable there, and the same request waits in the queue again, so
// the gate picks the next model. A stopped worker's task does not go on.
func (c *Coordinator) ModelUnavailable(ctx context.Context, p protocol.WorkerModelUnavailable, nodeID string) (protocol.WorkerModelUnavailableAnswer, error) {
	var none protocol.WorkerModelUnavailableAnswer
	if p.Owner == "" || p.Harness == "" || p.Model == "" {
		return none, reject("a model-unavailable report needs an owner, a harness and a model")
	}
	// The tracked start proves the machine was handed this start for this owner.
	if err := c.store.VerifyStartNode(nodeID, p.Ref, p.Owner); err != nil {
		return none, err
	}
	c.store.MarkModelUnavailable(nodeID, p.Harness, p.Model, p.Failure)
	c.logf("worker.model_unavailable", "node", nodeID, "host", c.hostname(nodeID), "start", p.Ref,
		"harness", p.Harness, "model", p.Model, "failure", p.Failure)
	raw, session, err := c.store.StartRequestAndSession(p.Ref)
	if err != nil {
		return none, err
	}
	var frame protocol.WorkerStartFrame
	if json.Unmarshal([]byte(raw), &frame) != nil {
		return none, reject("start %s kept no request, so it cannot move to another model", p.Ref)
	}
	if stopped, err := c.deps.WorkerStopped(session); err != nil || stopped {
		return none, err
	}
	ownerNode, err := c.deps.SessionNode(p.Owner)
	if err != nil {
		return none, err
	}
	frame.After = session
	ans, err := c.deps.EnqueueWorker(ctx, ownerNode, frame)
	if err != nil {
		return none, err
	}
	return protocol.WorkerModelUnavailableAnswer{Queued: true, QueueID: ans.QueueID}, nil
}
