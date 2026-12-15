package workers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// queueReason is why a start waits, as the lists and the answers say it.
const queueReason = "waiting for a machine with room"

type workerQueueAttempt struct {
	id    string
	at    int64
	seq   int64
	taken bool
	// began tells the drain that the launch is under way, so it can go on to
	// the next waiting start.
	began func()
}

type workerQueueKey struct{}

var errQueuedStartCancelled = errors.New("queued start was cancelled")

func RetryQueuedStart(err error) bool {
	return errors.Is(err, ErrMachineOffline)
}

// A replay goes through the same checks and picker as a new start. Only its
// place in the queue differs, so it cannot join itself or jump another start.
func (c *Coordinator) shouldQueueWorker(ctx context.Context, cands []protocol.ProjectView) (bool, error) {
	attempt, replay := ctx.Value(workerQueueKey{}).(*workerQueueAttempt)
	have := c.nodeLoads()
	for _, v := range cands {
		e, ok := have[v.NodeID]
		if !ok || !e.RoomKnown || e.Load.Room != protocol.RoomOK {
			continue
		}
		if replay {
			// Taking the row is the boundary between a cancellable wait and a launch.
			removed, err := c.DeleteQueuedStart(attempt.id)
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

func (c *Coordinator) EnqueueWorker(ctx context.Context, nodeID string, p protocol.WorkerStartFrame) (protocol.WorkerStartAnswer, error) {
	a, replay := ctx.Value(workerQueueKey{}).(*workerQueueAttempt)
	if !replay {
		a = &workerQueueAttempt{id: protocol.NewID("q"), at: c.now().UnixNano()}
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return protocol.WorkerStartAnswer{}, err
	}
	// Keep the original sequence when admission races with a load report.
	if !replay || a.taken {
		res, err := c.store.db.Exec(`INSERT OR IGNORE INTO gateway_worker_queue(seq,id,caller,owner,request,created_at) VALUES(NULLIF(?,0),?,?,?,?,?)`, a.seq, a.id, nodeID, p.Owner, string(raw), a.at)
		if err != nil {
			return protocol.WorkerStartAnswer{}, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return protocol.WorkerStartAnswer{}, err
		}
		c.queueCount().Add(n)
	}
	var position int
	if err = c.store.db.QueryRow(`SELECT COUNT(*) FROM gateway_worker_queue WHERE seq<=(SELECT seq FROM gateway_worker_queue WHERE id=?)`, a.id).Scan(&position); err != nil {
		return protocol.WorkerStartAnswer{}, err
	}
	if position == 0 {
		return protocol.WorkerStartAnswer{}, errQueuedStartCancelled
	}
	reason := fmt.Sprintf("queued #%d: %s", position, queueReason)
	if !replay {
		c.event("worker.queued", "", p.Owner, "", "queue="+a.id+" project="+p.Project)
		c.WakeQueue()
	}
	return protocol.WorkerStartAnswer{Queued: true, QueueID: a.id, Position: position, Reason: reason, Project: p.Project, Harness: p.Harness, Model: p.Model}, nil
}

// Reports coalesce into one drain. A report arriving during a launch requests
// another pass, including when the previous pass found no room.
func (c *Coordinator) WakeQueue() {
	if c.queueCount().Load() == 0 {
		return
	}
	c.queueVersion().Add(1)
	if !c.queueRunning().CompareAndSwap(false, true) {
		return
	}
	if !c.goBackground(func(ctx context.Context) {
		for {
			version := c.queueVersion().Load()
			c.DrainQueue(ctx)
			c.queueRunning().Store(false)
			if version == c.queueVersion().Load() || !c.queueRunning().CompareAndSwap(false, true) {
				return
			}
		}
	}) {
		c.queueRunning().Store(false)
	}
}

// DrainQueue goes through the waiting starts in order. Each start that
// has room launches on its own, so several machines can start at once; the
// drain waits only until that launch is under way.
func (c *Coordinator) DrainQueue(parent context.Context) {
	if c.queueCount().Load() == 0 {
		return
	}
	snap, err := c.store.deps.Settings()
	if err != nil {
		c.logf("error", "where", "worker queue settings", "err", err)
		return
	}
	var after int64
	for parent.Err() == nil && c.queueCount().Load() > 0 {
		var a workerQueueAttempt
		var caller, owner, raw string
		err := c.store.db.QueryRow(`SELECT id,caller,owner,request,created_at,seq FROM gateway_worker_queue WHERE seq>? ORDER BY seq LIMIT 1`, after).Scan(&a.id, &caller, &owner, &raw, &a.at, &a.seq)
		if errors.Is(err, sql.ErrNoRows) {
			return
		}
		if err != nil {
			c.logf("error", "where", "worker queue", "err", err)
			return
		}
		after = a.seq
		var p protocol.WorkerStartFrame
		if err = json.Unmarshal([]byte(raw), &p); err != nil {
			// One bad row must not stop the starts behind it at every wake.
			c.logf("error", "where", "worker queue decode", "queue", a.id, "err", err)
			if err := c.dropQueuedStart(parent, a.id, owner, "", "", "the gateway could not read the stored start. Start it again"); err != nil {
				c.logf("error", "where", "worker queue remove", "err", err)
				return
			}
			continue
		}
		if dropped, err := c.expireGatewayQueuedStart(parent, a, p, snap); err != nil {
			c.logf("error", "where", "worker queue expiry", "err", err)
			return
		} else if dropped {
			continue
		}
		// Only the owner's machine may send the task, so the start waits for it.
		if c.conn(caller) == nil {
			continue
		}
		began := make(chan struct{})
		a.began = sync.OnceFunc(func() { close(began) })
		done := make(chan struct{})
		if !c.goBackground(func(ctx context.Context) {
			defer close(done)
			c.runQueuedStart(ctx, &a, caller, p)
		}) {
			return
		}
		select {
		case <-began:
		case <-done:
		}
	}
}

// runQueuedStart passes one waiting start through placement again and tells its
// owner when it did not start. A start that still has no room stays in the
// queue.
func (c *Coordinator) runQueuedStart(parent context.Context, a *workerQueueAttempt, nodeID string, p protocol.WorkerStartFrame) {
	ctx, cancel := context.WithTimeout(context.WithValue(parent, workerQueueKey{}, a), launchWait)
	defer cancel()
	start := c.Start
	if p.Resume {
		start = func(ctx context.Context, nodeID string, p protocol.WorkerStartFrame, _ ...bool) (protocol.WorkerStartAnswer, error) {
			return c.resumeQueued(ctx, nodeID, p)
		}
	}
	out, err := start(ctx, nodeID, p)
	if errors.Is(err, errQueuedStartCancelled) || (err == nil && out.Queued) {
		return
	}
	// Placement can see a machine online just before its connection drops.
	// Keep this wait for the next connection or queue-expiry pass.
	if RetryQueuedStart(err) {
		return
	}
	// A machine that answered may take the next start now.
	defer c.WakeQueue()
	if _, derr := c.DeleteQueuedStart(a.id); derr != nil {
		c.logf("error", "where", "worker queue remove", "err", derr)
		return
	}
	// A start in a worktree goes on in the background: its machine reports it.
	if err == nil && out.Starting {
		return
	}
	// A resumed worker already has its task: the message that woke it.
	if err == nil && !p.Resume {
		task := p.BriefText()
		if out.Task != "" {
			task = out.Task
		}
		// Only the owner's daemon may send a task as the owner.
		if target := c.conn(nodeID); target == nil {
			err = ErrNodeGone
		} else {
			_, err = target(ctx, "worker.task", protocol.WorkerQueuedStart{Ref: out.StartRef, Owner: p.Owner, SessionID: out.SessionID, Project: out.Project, Harness: out.Harness, Task: task, Title: p.Title, FromCTO: p.FromCTO, Permissions: out.Permissions, Worktree: out.Worktree, Branch: out.Branch, Base: out.Base, ProjectRules: out.ProjectRules, OSSandbox: out.OSSandbox})
		}
	}
	// The owner hears from a worker when it finishes, blocks or fails to start.
	if err == nil {
		return
	}
	msg, created, nerr := c.store.startReportNotice(p.Owner, "gateway-queue:"+a.id, "[agent-net worker notice]\nstatus: not started\nnote: "+err.Error())
	if nerr != nil {
		c.logf("error", "where", "worker queue notice", "err", nerr)
	} else if created {
		c.dispatch(ctx, msg)
	}
}

// resumeQueued starts an ended worker whose restart waited for room. It stays
// on the machine that holds its session.
func (c *Coordinator) resumeQueued(ctx context.Context, nodeID string, p protocol.WorkerStartFrame) (protocol.WorkerStartAnswer, error) {
	var none protocol.WorkerStartAnswer
	a, ok, err := c.deps.WorkerForContinue(p.Continue, p.Owner)
	if err != nil {
		return none, err
	}
	if !ok || a.Worker == nil {
		return none, reject("worker %s is no longer known", p.Continue)
	}
	target := c.conn(a.NodeID)
	if target == nil {
		return c.EnqueueWorker(ctx, nodeID, p)
	}
	info, err := c.deps.NodesInfo()
	if err != nil {
		return none, err
	}
	cands, err := c.WorkerQueueCandidates(ctx, []protocol.ProjectView{{NodeID: a.NodeID}}, func(id string) *protocol.NodeView {
		for i := range info.Nodes {
			if info.Nodes[i].NodeID == id {
				return &info.Nodes[i]
			}
		}
		return nil
	})
	if err != nil {
		return none, err
	}
	if len(cands) == 0 {
		return c.EnqueueWorker(ctx, nodeID, p)
	}
	if wait, err := c.shouldQueueWorker(ctx, cands); err != nil {
		return none, err
	} else if wait {
		return c.EnqueueWorker(ctx, nodeID, p)
	}
	if why := c.resumeRefusal(a); why != "" {
		return none, reject("worker %s was not started again: %s", p.Continue, why)
	}
	if err := c.deps.SetWorkerRunActive(a.NodeID, p.Continue); err != nil {
		return none, err
	}
	return c.callWorkerResume(ctx, nodeID, target, a, p)
}

// cancelGatewayQueuedStart removes a waiting start. Only its owner, the owner
// at a command line or the CTO may.
func (c *Coordinator) cancelGatewayQueuedStart(req protocol.AgentView, p protocol.WorkerStopFrame, validate ...bool) (map[string]any, error) {
	var owner string
	err := c.store.db.QueryRow(`SELECT owner FROM gateway_worker_queue WHERE id=?`, p.Session).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, reject("no queued start has the ID %q (it may have started: see `agent-net workers`)", p.Session)
	}
	if err != nil {
		return nil, err
	}
	if req.SessionID != owner && !protocol.IsOwner(req.Harness) && !protocol.IsCTO(req.Harness) {
		return nil, reject("only the worker's owner or the person at the command line can stop it")
	}
	if len(validate) > 0 && validate[0] {
		return nil, nil
	}
	_, err = c.DeleteQueuedStart(p.Session)
	if err == nil {
		c.event("worker.queue_cancelled", "", p.Requester, "", "queue="+p.Session)
		c.WakeQueue()
	}
	return map[string]any{"stopped": true}, err
}

// DropQueuedAfter removes the waits that a stop of a worker session ends: its
// restart, and its move to another model.
func (c *Coordinator) DropQueuedAfter(session string) error {
	if c.queueCount().Load() == 0 {
		return nil
	}
	res, err := c.store.db.Exec(`DELETE FROM gateway_worker_queue WHERE CASE WHEN json_valid(request) THEN json_extract(request,'$.after') END=?`, session)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	c.queueCount().Add(-n)
	return err
}

// ResumeIsQueued tells whether a restart of this worker session waits already.
func (c *Coordinator) ResumeIsQueued(session string) (bool, error) {
	if c.queueCount().Load() == 0 {
		return false, nil
	}
	var n int
	err := c.store.db.QueryRow(`SELECT COUNT(*) FROM gateway_worker_queue WHERE CASE WHEN json_valid(request) THEN json_extract(request,'$.after')=? AND json_extract(request,'$.resume') END`, session).Scan(&n)
	return n > 0, err
}

// QueuedStarts lists the waiting starts for the owner's views, first in line
// first.
func (c *Coordinator) QueuedStarts() ([]protocol.QueuedWorker, error) {
	if c.queueCount().Load() == 0 {
		return nil, nil
	}
	rows, err := c.store.db.Query(`SELECT id,owner,request,created_at FROM gateway_worker_queue ORDER BY seq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []protocol.QueuedWorker
	for rows.Next() {
		var q protocol.QueuedWorker
		var raw string
		var at int64
		if err := rows.Scan(&q.QueueID, &q.Owner, &raw, &at); err != nil {
			return nil, err
		}
		// A row that cannot be read is listed, so it can still be cancelled.
		var p protocol.WorkerStartFrame
		_ = json.Unmarshal([]byte(raw), &p)
		q.Position, q.QueuedAt, q.Reason = len(out)+1, at/int64(time.Second), queueReason
		q.Project, q.Harness, q.Model = p.Project, p.Harness, p.Model
		out = append(out, q)
	}
	return out, rows.Err()
}

// The count changes only with rows this gateway actually inserts or removes.
// In particular, a cancelled replay cannot decrement it twice.
func (c *Coordinator) InitQueueCount() error {
	var count int64
	if err := c.store.db.QueryRow(`SELECT COUNT(*) FROM gateway_worker_queue`).Scan(&count); err != nil {
		return err
	}
	c.queueCount().Store(count)
	return nil
}

func (c *Coordinator) DeleteQueuedStart(id string) (bool, error) {
	res, err := c.store.db.Exec(`DELETE FROM gateway_worker_queue WHERE id=?`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	c.queueCount().Add(-n)
	return n > 0, nil
}

// Priority belongs to a machine, so an older wait cannot reserve a machine
// that does not have its project or cannot run its harness.
func (c *Coordinator) WorkerQueueCandidates(ctx context.Context, cands []protocol.ProjectView, nodeByID func(string) *protocol.NodeView) ([]protocol.ProjectView, error) {
	if c.queueCount().Load() == 0 {
		return cands, nil
	}
	before := int64(1<<63 - 1)
	a, replay := ctx.Value(workerQueueKey{}).(*workerQueueAttempt)
	busy := map[string]bool{}
	if replay {
		before = a.seq
		// Read before the rows: a launch that lands in between has its row
		// back by then, so it is seen either here or there.
		for _, v := range cands {
			busy[v.NodeID] = c.nodeInFlight(v.NodeID) > 0
		}
	}
	rows, err := c.store.db.Query(`SELECT request FROM gateway_worker_queue WHERE seq<? ORDER BY seq`, before)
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
		if json.Unmarshal([]byte(raw), &p) != nil {
			continue // the drain drops it
		}
		var earlier []protocol.ProjectView
		harness := p.Harness
		if p.Continue != "" {
			old, ok, err := c.deps.WorkerForContinue(p.Continue, p.Owner)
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
			earlier, err = c.workerCandidates(p)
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
		// A waiting start goes to a machine only after the last one it was
		// given has answered, so one machine is not filled past its room.
		if !blocked[v.NodeID] && !busy[v.NodeID] {
			keep = append(keep, v)
		}
	}
	return keep, nil
}

func (c *Coordinator) expireGatewayQueuedStart(ctx context.Context, a workerQueueAttempt, p protocol.WorkerStartFrame, snap settings.Snapshot) (bool, error) {
	project := p.Project
	// Stored requests keep paths and continue IDs for placement. Settings
	// still belong to the registered project, including waits from before upgrade.
	if p.Continue != "" && project == "" {
		old, ok, err := c.deps.WorkerForContinue(p.Continue, p.Owner)
		if err != nil {
			return false, err
		}
		if ok && old.Worker != nil {
			project = old.Worker.Project
		}
	} else if filepath.IsAbs(project) {
		cands, err := c.workerCandidates(p)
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
	err := c.store.db.QueryRow(`SELECT online,last_seen,harness FROM sessions WHERE id=?`, p.Owner).Scan(&online, &lastSeen, &harness)
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		return false, err
	}
	now := c.now()
	var reason string
	if now.Sub(time.Unix(0, a.at)) >= timeout {
		reason = fmt.Sprintf("it waited %s in the queue and the machine still had no room", timeout)
	} else if !online && now.Sub(time.Unix(0, max(lastSeen, a.at))) >= grace {
		reason = "its owner ended or stayed offline while the start waited in the queue"
	}
	if reason == "" {
		return false, nil
	}
	return true, c.dropQueuedStart(ctx, a.id, p.Owner, project, p.Harness, reason)
}

// dropQueuedStart ends a wait that will not become a worker, and tells the
// owner when there is a session to tell: not the person at the command line, a
// bot, or a session that is gone.
func (c *Coordinator) dropQueuedStart(ctx context.Context, id, owner, project, harness, reason string) error {
	removed, err := c.DeleteQueuedStart(id)
	if err != nil || !removed {
		return err
	}
	c.event("worker.not_started", "", owner, "", "queue="+id+" project="+project+" reason="+reason)
	var kind string
	err = c.store.db.QueryRow(`SELECT harness FROM sessions WHERE id=?`, owner).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) || kind == "bot" || protocol.IsOwner(kind) {
		return nil
	}
	if err != nil {
		return err
	}
	notice, created, err := c.store.startReportNotice(owner, "gateway-queue:"+id, protocol.WorkerNotStartedText(project, harness, reason))
	if err != nil {
		return err
	}
	if created {
		c.dispatch(ctx, notice)
	}
	return nil
}
