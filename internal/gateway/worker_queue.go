package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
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
	have := g.usage.all()
	for _, v := range cands {
		e, ok := have[v.NodeID]
		if !ok || g.store.now().Sub(e.at) > protocol.UsageStaleSeconds*time.Second || e.rep.Workers == nil || e.rep.Workers.Headroom < -0.999 || e.rep.Workers.Room != protocol.RoomOK {
			continue
		}
		if replay {
			// Taking the row is the boundary between a cancellable wait and a launch.
			removed, err := g.deleteGatewayQueuedStart(attempt.id)
			if err != nil {
				return false, err
			}
			if !removed {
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
		res, err := g.store.db.Exec(`INSERT OR IGNORE INTO gateway_worker_queue(seq,id,caller,owner,request,created_at) VALUES(NULLIF(?,0),?,?,?,?,?)`, a.seq, a.id, nc.id, p.Owner, string(raw), a.at)
		if err != nil {
			return protocol.WorkerStartAnswer{}, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return protocol.WorkerStartAnswer{}, err
		}
		g.workerQueueCount.Add(n)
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
	if g.workerQueueCount.Load() == 0 {
		return
	}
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
	if g.workerQueueCount.Load() == 0 {
		return
	}
	snap, err := g.store.SettingsSnapshot()
	if err != nil {
		g.logLine("error", "where", "worker queue settings", "err", err)
		return
	}
	var after int64
	for parent.Err() == nil && g.workerQueueCount.Load() > 0 {
		var a workerQueueAttempt
		var caller, raw string
		err := g.store.db.QueryRow(`SELECT id,caller,request,created_at,seq FROM gateway_worker_queue WHERE seq>? ORDER BY seq LIMIT 1`, after).Scan(&a.id, &caller, &raw, &a.at, &a.seq)
		if errors.Is(err, sql.ErrNoRows) {
			return
		}
		if err != nil {
			g.logLine("error", "where", "worker queue", "err", err)
			return
		}
		after = a.seq
		var p protocol.WorkerStartFrame
		if err = json.Unmarshal([]byte(raw), &p); err != nil {
			g.logLine("error", "where", "worker queue decode", "err", err)
			return
		}
		if dropped, err := g.expireGatewayQueuedStart(parent, a, p, snap); err != nil {
			g.logLine("error", "where", "worker queue expiry", "err", err)
			return
		} else if dropped {
			continue
		}
		ctx, cancel := context.WithTimeout(context.WithValue(parent, workerQueueKey{}, &a), launchWait)
		out, err := g.workerStart(ctx, &nodeConn{id: caller}, p)
		if errors.Is(err, errQueuedStartCancelled) {
			cancel()
			continue
		}
		if err == nil && out.Queued && out.QueueID == a.id {
			cancel()
			continue
		}
		if _, derr := g.deleteGatewayQueuedStart(a.id); derr != nil {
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
	_, err = g.deleteGatewayQueuedStart(p.Session)
	if err == nil {
		g.store.Event("worker.queue_cancelled", "", p.Requester, "", "queue="+p.Session)
		g.wakeWorkerQueue()
	}
	return map[string]any{"stopped": true}, true, err
}

// The count changes only with rows this gateway actually inserts or removes.
// In particular, a cancelled replay cannot decrement it twice.
func (g *Gateway) initWorkerQueueCount() error {
	var count int64
	if err := g.store.db.QueryRow(`SELECT COUNT(*) FROM gateway_worker_queue`).Scan(&count); err != nil {
		return err
	}
	g.workerQueueCount.Store(count)
	return nil
}

func (g *Gateway) deleteGatewayQueuedStart(id string) (bool, error) {
	res, err := g.store.db.Exec(`DELETE FROM gateway_worker_queue WHERE id=?`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	g.workerQueueCount.Add(-n)
	return n > 0, nil
}

// Priority belongs to a machine, so an older wait cannot reserve a machine
// that does not have its project or cannot run its harness.
func (g *Gateway) workerQueueCandidates(ctx context.Context, cands []protocol.ProjectView, nodeByID func(string) *protocol.NodeView) ([]protocol.ProjectView, error) {
	if g.workerQueueCount.Load() == 0 {
		return cands, nil
	}
	before := int64(1<<63 - 1)
	if a, ok := ctx.Value(workerQueueKey{}).(*workerQueueAttempt); ok {
		before = a.seq
	}
	rows, err := g.store.db.Query(`SELECT request FROM gateway_worker_queue WHERE seq<? ORDER BY seq`, before)
	if err != nil {
		return nil, err
	}
	var requests []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return nil, err
		}
		requests = append(requests, raw)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	blocked := map[string]bool{}
	for _, raw := range requests {
		var p protocol.WorkerStartFrame
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return nil, err
		}
		var earlier []protocol.ProjectView
		harness := p.Harness
		if p.Continue != "" {
			old, ok, err := g.store.workerForContinue(p.Continue, p.Owner)
			if err != nil {
				return nil, err
			}
			if !ok || old.Worker == nil {
				continue
			}
			earlier = []protocol.ProjectView{{NodeID: old.NodeID}}
			if harness == "" {
				harness = old.Harness
			}
		} else {
			earlier, err = g.workerCandidates(p)
			if err != nil {
				return nil, err
			}
		}
		for _, v := range earlier {
			n := nodeByID(v.NodeID)
			if n == nil || !n.Online || n.Launch == nil || !*n.Launch {
				continue
			}
			for _, h := range n.Harnesses {
				if harness == "" || h.Name == harness {
					blocked[v.NodeID] = true
					break
				}
			}
		}
	}
	var keep []protocol.ProjectView
	for _, v := range cands {
		if !blocked[v.NodeID] {
			keep = append(keep, v)
		}
	}
	return keep, nil
}

func (g *Gateway) expireGatewayQueuedStart(ctx context.Context, a workerQueueAttempt, p protocol.WorkerStartFrame, snap settings.Snapshot) (bool, error) {
	project := p.Project
	// Stored requests keep paths and continue IDs for placement. Settings
	// still belong to the registered project, including waits from before upgrade.
	if p.Continue != "" && project == "" {
		old, ok, err := g.store.workerForContinue(p.Continue, p.Owner)
		if err != nil {
			return false, err
		}
		if ok && old.Worker != nil {
			project = old.Worker.Project
		}
	} else if filepath.IsAbs(project) {
		cands, err := g.workerCandidates(p)
		if err != nil {
			return false, err
		}
		if len(cands) > 0 {
			project = cands[0].Name
		}
	}
	where := settings.Where{Repo: project}
	timeout := snap.Duration("workers.queue_timeout", where)
	grace := snap.Duration("workers.caller_gone_grace", where)
	var online bool
	var lastSeen int64
	var harness string
	err := g.store.db.QueryRow(`SELECT online,last_seen,harness FROM sessions WHERE id=?`, p.Owner).Scan(&online, &lastSeen, &harness)
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		return false, err
	}
	now := g.store.now()
	var reason string
	if now.Sub(time.Unix(0, a.at)) >= timeout {
		reason = fmt.Sprintf("it waited %s in the queue and the machine still had no room", timeout)
	} else if !online && now.Sub(time.Unix(0, max(lastSeen, a.at))) >= grace {
		reason = "its owner ended or stayed offline while the start waited in the queue"
	}
	if reason == "" {
		return false, nil
	}
	removed, err := g.deleteGatewayQueuedStart(a.id)
	if err != nil || !removed {
		return removed, err
	}
	g.store.Event("worker.not_started", "", p.Owner, "", "queue="+a.id+" reason="+reason)
	if !missing && harness != "bot" && !protocol.IsOwner(harness) {
		body := protocol.WorkerNotStartedText(project, p.Harness, reason)
		notice, created, err := g.store.startReportNotice(p.Owner, "gateway-queue:"+a.id, body)
		if err != nil {
			return true, err
		}
		if created {
			g.dispatch(ctx, notice)
		}
	}
	return true, nil
}
