package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

type workerQueueAttempt struct {
	id    string
	at    int64
	seq   int64
	taken bool
}
type workerQueueKey struct{}

var errQueuedStartCancelled = errors.New("queued start was cancelled")

// A replay goes through the same checks and picker as a new start. Only its
// place in the queue differs, so it cannot join itself or jump another start.
func (g *Gateway) shouldQueueWorker(ctx context.Context, cands []protocol.ProjectView) (bool, error) {
	attempt, replay := ctx.Value(workerQueueKey{}).(*workerQueueAttempt)
	if !replay {
		var waiting bool
		if err := g.store.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM gateway_worker_queue)`).Scan(&waiting); err != nil {
			return false, err
		}
		if waiting {
			return true, nil
		}
	}
	have := g.usage.all()
	for _, v := range cands {
		e, ok := have[v.NodeID]
		if !ok || g.store.now().Sub(e.at) > protocol.UsageStaleSeconds*time.Second || e.rep.Workers == nil || e.rep.Workers.Headroom < -0.999 || e.rep.Workers.Room != protocol.RoomOK {
			continue
		}
		if replay {
			// Taking the row is the boundary between a cancellable wait and a launch.
			res, err := g.store.db.Exec(`DELETE FROM gateway_worker_queue WHERE id=?`, attempt.id)
			if err != nil {
				return false, err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return false, err
			}
			if n == 0 {
				return false, errQueuedStartCancelled
			}
			attempt.taken = true
		}
		return false, nil
	}
	return true, nil
}

func (g *Gateway) enqueueWorker(ctx context.Context, nc *nodeConn, p protocol.WorkerStartFrame) (protocol.WorkerStartAnswer, error) {
	a, replay := ctx.Value(workerQueueKey{}).(*workerQueueAttempt)
	if !replay {
		a = &workerQueueAttempt{id: protocol.NewID("q"), at: g.store.now().UnixNano()}
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return protocol.WorkerStartAnswer{}, err
	}
	// Keep the original sequence when admission races with a load report.
	if !replay || a.taken {
		if _, err = g.store.db.Exec(`INSERT OR IGNORE INTO gateway_worker_queue(seq,id,caller,owner,request,created_at) VALUES(NULLIF(?,0),?,?,?,?,?)`, a.seq, a.id, nc.id, p.Owner, string(raw), a.at); err != nil {
			return protocol.WorkerStartAnswer{}, err
		}
	}
	var position int
	if err = g.store.db.QueryRow(`SELECT COUNT(*) FROM gateway_worker_queue WHERE seq<=(SELECT seq FROM gateway_worker_queue WHERE id=?)`, a.id).Scan(&position); err != nil {
		return protocol.WorkerStartAnswer{}, err
	}
	if position == 0 {
		return protocol.WorkerStartAnswer{}, errQueuedStartCancelled
	}
	reason := fmt.Sprintf("queued #%d: waiting for a machine with room", position)
	if !replay {
		g.store.Event("worker.queued", "", p.Owner, "", "queue="+a.id+" project="+p.Project)
	}
	return protocol.WorkerStartAnswer{Queued: true, QueueID: a.id, Position: position, Reason: reason, Project: p.Project, Harness: p.Harness, Model: p.Model}, nil
}

// Reports coalesce into one drain. A report arriving during a launch requests
// another pass, including when the previous pass found no room.
func (g *Gateway) wakeWorkerQueue() {
	g.workerQueueVersion.Add(1)
	if !g.workerQueueRunning.CompareAndSwap(false, true) {
		return
	}
	if !g.goBackground(func(ctx context.Context) {
		for {
			version := g.workerQueueVersion.Load()
			g.drainWorkerQueue(ctx)
			g.workerQueueRunning.Store(false)
			if version == g.workerQueueVersion.Load() || !g.workerQueueRunning.CompareAndSwap(false, true) {
				return
			}
		}
	}) {
		g.workerQueueRunning.Store(false)
	}
}

func (g *Gateway) drainWorkerQueue(parent context.Context) {
	for parent.Err() == nil {
		var a workerQueueAttempt
		var caller, raw string
		err := g.store.db.QueryRow(`SELECT id,caller,request,created_at,seq FROM gateway_worker_queue ORDER BY seq LIMIT 1`).Scan(&a.id, &caller, &raw, &a.at, &a.seq)
		if errors.Is(err, sql.ErrNoRows) {
			return
		}
		if err != nil {
			g.logLine("error", "where", "worker queue", "err", err)
			return
		}
		var p protocol.WorkerStartFrame
		if err = json.Unmarshal([]byte(raw), &p); err != nil {
			g.logLine("error", "where", "worker queue decode", "err", err)
			return
		}
		ctx, cancel := context.WithTimeout(context.WithValue(parent, workerQueueKey{}, &a), launchWait)
		out, err := g.workerStart(ctx, &nodeConn{id: caller}, p)
		if errors.Is(err, errQueuedStartCancelled) {
			cancel()
			continue
		}
		if err == nil && out.Queued && out.QueueID == a.id {
			cancel()
			return
		}
		if _, derr := g.store.db.Exec(`DELETE FROM gateway_worker_queue WHERE id=?`, a.id); derr != nil {
			g.logLine("error", "where", "worker queue remove", "err", derr)
			cancel()
			return
		}
		if err == nil && !out.Queued && !out.Starting {
			task := p.BriefText()
			if out.Task != "" {
				task = out.Task
			}
			// Only the owner's daemon may send a task as the owner.
			target := g.conn(caller)
			if target == nil {
				err = errNodeGone
			} else {
				_, err = target.call(ctx, "worker.task", protocol.WorkerQueuedStart{Ref: out.StartRef, Owner: p.Owner, SessionID: out.SessionID, Project: out.Project, Harness: out.Harness, Task: task, Title: p.Title, FromCTO: p.FromCTO, Permissions: out.Permissions, Worktree: out.Worktree, Branch: out.Branch, Base: out.Base, ProjectRules: out.ProjectRules, OSSandbox: out.OSSandbox})
			}
		}
		if !out.Queued && !out.Starting {
			body := protocol.WorkerStartedText(out.SessionID, out.Harness, out.Model, out.Project, out.Hostname, time.Duration(g.store.now().UnixNano()-a.at), out.Why)
			if err != nil {
				body = "[agent-net worker notice]\nstatus: not started\nnote: " + err.Error()
			}
			var msg protocol.Message
			var created bool
			var nerr error
			if err != nil {
				msg, created, nerr = g.store.startReportNotice(p.Owner, "gateway-queue:"+a.id, body)
			} else {
				msg, created, nerr = g.store.StoreMessage(protocol.MsgSend{Sender: out.SessionID, Recipient: p.Owner, Type: protocol.TypeNotification, Body: body, WorkerNotice: true, IdempotencyKey: "gateway-queue:" + a.id})
			}
			if nerr != nil {
				g.logLine("error", "where", "worker queue notice", "err", nerr)
			} else if created {
				g.dispatch(ctx, msg)
			}
		}
		cancel()
	}
}

func (g *Gateway) cancelGatewayQueuedStart(req protocol.AgentView, p protocol.WorkerStopFrame, validate ...bool) (map[string]any, bool, error) {
	var owner string
	err := g.store.db.QueryRow(`SELECT owner FROM gateway_worker_queue WHERE id=?`, p.Session).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	if req.SessionID != owner && !protocol.IsOwner(req.Harness) {
		return nil, true, reject("only the worker's owner or the person at the command line can stop it")
	}
	if len(validate) > 0 && validate[0] {
		return nil, true, nil
	}
	_, err = g.store.db.Exec(`DELETE FROM gateway_worker_queue WHERE id=?`, p.Session)
	if err == nil {
		g.store.Event("worker.queue_cancelled", "", p.Requester, "", "queue="+p.Session)
		g.wakeWorkerQueue()
	}
	return map[string]any{"stopped": true}, true, err
}
