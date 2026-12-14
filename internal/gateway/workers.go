package gateway

import (
	"context"
	"errors"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/workers"
)

// Workers (decision 0002). The gateway never runs a process. It checks a
// request, finds the machine that holds the project, and asks that machine's
// daemon to start the worker. Every refusal is an event and a log line. The
// work lives in internal/workers; this file reads the frames.

var errMachineOffline = workers.ErrMachineOffline

func (g *Gateway) serveWorker(ctx context.Context, nc *nodeConn, h protocol.Header, raw []byte) {
	start, sent := time.Now(), 0
	defer g.startWait(h.Type, nc.id)()
	defer g.finishRequest(h, nc.id, start, &sent)
	data, err := g.handleWorker(ctx, nc, h.Type, raw)
	if err != nil {
		var rj Rejection
		if !errors.As(err, &rj) {
			g.logLine("error", "node", nc.id, "where", h.Type, "err", err)
		}
	}
	reply, eerr := protocol.EncodeResult(h.ID, data, err)
	if eerr != nil {
		g.logLine("error", "where", "encode result", "err", eerr)
		return
	}
	sent = len(reply)
	nc.write(ctx, reply)
}

// handleWorker answers one worker.* frame. A refusal of the worker package
// leaves as the gateway's own.
func (g *Gateway) handleWorker(ctx context.Context, nc *nodeConn, typ string, raw []byte) (any, error) {
	data, err := g.routeWorker(ctx, nc, typ, raw)
	return data, wrapWorkersErr(err)
}

func (g *Gateway) routeWorker(ctx context.Context, nc *nodeConn, typ string, raw []byte) (any, error) {
	switch typ {
	case "worker.judge.pick":
		p, err := decodeOperator[protocol.DifficultyJudgePick](raw)
		if err != nil {
			return nil, err
		}
		return g.workers().PickDifficultyJudge(nc.id, p)
	case "worker.role.pick":
		p, err := decodeOperator[protocol.RolePickRequest](raw)
		if err != nil {
			return nil, err
		}
		return g.workers().PickRole(nc.id, p)
	case "worker.profile.list", "worker.profile.add", "worker.profile.remove":
		p, err := decodeOperator[protocol.WorkerProfileFrame](raw)
		if err != nil {
			return nil, err
		}
		return g.workerProfileAction(ctx, nc.id, typ, p)
	case "worker.model_unavailable":
		p, err := decodeOperator[protocol.WorkerModelUnavailable](raw)
		if err != nil {
			return nil, reject("bad worker.model_unavailable")
		}
		return g.workerModelUnavailable(ctx, p, nc.id)
	case "worker.start":
		p, err := decodeOperator[protocol.WorkerStartFrame](raw)
		if err != nil {
			return nil, err
		}
		return g.workers().StartFrame(ctx, nc.id, p)
	case "worker.precheck":
		p, err := decode[protocol.WorkerStartFrame](raw)
		if err != nil {
			return nil, reject("bad worker.precheck")
		}
		return g.workers().PrecheckFrame(ctx, nc.id, p)
	case "worker.cost":
		p, err := decode[protocol.WorkerCostQuery](raw)
		if err != nil {
			return nil, reject("bad worker.cost")
		}
		cost, priceKnown, known := g.store.RunCost(p.Model, p.Tokens)
		return protocol.WorkerCostReply{Cost: cost, Known: known, PriceKnown: priceKnown}, nil
	case "worker.start_report":
		p, err := decode[protocol.WorkerStartReport](raw)
		if err != nil {
			return nil, reject("bad worker.start_report")
		}
		return nil, g.workers().StartReport(ctx, nc.id, p)
	case "worker.stop":
		p, err := decodeOperator[protocol.WorkerStopFrame](raw)
		if err != nil {
			return nil, err
		}
		return g.workers().Stop(ctx, nc.id, p)
	case "worker.assessment":
		p, err := decode[protocol.WorkerAssessment](raw)
		if err != nil || p.RunID == "" || p.SessionID == "" {
			return nil, reject("bad worker.assessment")
		}
		return nil, g.workers().RecordAssessment(nc.id, p)
	case "worker.run_state":
		p, err := decode[protocol.WorkerRunState](raw)
		if err != nil {
			return nil, err
		}
		return nil, g.workers().RunState(nc.id, p)
	case "worker.stopped":
		p, err := decode[protocol.WorkerStopped](raw)
		if err != nil {
			return nil, reject("bad worker.stopped")
		}
		return nil, g.workers().WorkerStopped(ctx, nc.id, p)
	case "worker.not_started":
		p, err := decode[protocol.WorkerNotStarted](raw)
		if err != nil {
			return nil, reject("bad worker.not_started")
		}
		return nil, g.workers().NotStarted(ctx, nc.id, p)
	case "worker.queued_start":
		p, err := decode[protocol.WorkerQueuedStart](raw)
		if err != nil {
			return nil, reject("bad worker.queued_start")
		}
		return nil, g.workers().QueuedStart(ctx, nc.id, p)
	case "worker.cleanup":
		p, err := decode[protocol.WorkerCleanup](raw)
		if err != nil || p.MaxAgeSeconds <= 0 {
			return nil, reject("bad worker.cleanup")
		}
		return g.workers().Cleanup(ctx, nc.id, p)
	}
	return nil, reject("unknown frame type %q", typ)
}
