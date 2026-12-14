package gateway

import (
	"context"
	"encoding/json"

	"github.com/niparis/agent-net/internal/protocol"
)

// workerModelUnavailable serves "worker.model_unavailable": an automatic start
// failed at launch because the machine could not run its model. The model is
// marked unavailable there, and the same request waits in the queue again, so
// the gate picks the next model. A stopped worker's task does not go on.
func (g *Gateway) workerModelUnavailable(ctx context.Context, p protocol.WorkerModelUnavailable, nodeID string) (protocol.WorkerModelUnavailableAnswer, error) {
	var none protocol.WorkerModelUnavailableAnswer
	if p.Owner == "" || p.Harness == "" || p.Model == "" {
		return none, reject("a model-unavailable report needs an owner, a harness and a model")
	}
	// The tracked start proves the machine was handed this start for this owner.
	if err := g.store.verifyStartNode(nodeID, p.Ref, p.Owner); err != nil {
		return none, err
	}
	g.store.markModelUnavailable(nodeID, p.Harness, p.Model, p.Failure)
	g.logLine("worker.model_unavailable", "node", nodeID, "host", g.store.hostname(nodeID), "start", p.Ref,
		"harness", p.Harness, "model", p.Model, "failure", p.Failure)
	var raw, session string
	if err := g.store.db.QueryRow(`SELECT request, session_id FROM worker_starts WHERE ref=?`, p.Ref).Scan(&raw, &session); err != nil {
		return none, err
	}
	var frame protocol.WorkerStartFrame
	if json.Unmarshal([]byte(raw), &frame) != nil {
		return none, reject("start %s kept no request, so it cannot move to another model", p.Ref)
	}
	if stopped, err := g.store.WorkerStopped(session); err != nil || stopped {
		return none, err
	}
	ownerNode, err := g.store.SessionNode(p.Owner)
	if err != nil {
		return none, err
	}
	frame.After = session
	ans, err := g.enqueueWorker(ctx, &nodeConn{id: ownerNode}, frame)
	if err != nil {
		return none, err
	}
	return protocol.WorkerModelUnavailableAnswer{Queued: true, QueueID: ans.QueueID}, nil
}
