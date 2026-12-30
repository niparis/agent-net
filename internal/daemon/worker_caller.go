package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The caller of a worker is decided by the gateway (decision 0250): the session
// its record names, the session that replaced it, or while that one is gone, a
// live session of its Agent. This machine asks the gateway and does not judge
// alone. Its own record can name a caller that a replace has since moved, and
// only the gateway knows every live session of the caller's Agent.

// askWorkerCaller asks the gateway who stands for the caller of the worker
// session. An empty requester asks whether any session does.
func (d *Daemon) askWorkerCaller(ctx context.Context, session, requester string) (protocol.WorkerCallerAnswer, error) {
	var ans protocol.WorkerCallerAnswer
	data, err := d.call(ctx, protocol.FrameQueryWorkerCaller, protocol.QueryWorkerCaller{Session: session, Requester: requester})
	if err != nil {
		return ans, err
	}
	return ans, json.Unmarshal(data, &ans)
}

// workerCallerStands says whether requester may act for the caller of the
// worker session, as the gateway judges it. A gateway that cannot say counts
// as no.
func (d *Daemon) workerCallerStands(ctx context.Context, session, requester string) bool {
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	ans, err := d.askWorkerCaller(cctx, session, requester)
	return err == nil && ans.Stands
}

// ownerOffline says whether no session stands for the caller of the worker
// session. A gateway that cannot be reached does not count: nobody can tell.
func (d *Daemon) ownerOffline(ctx context.Context, session, owner string) bool {
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	ans, err := d.askWorkerCaller(cctx, session, "")
	if err == nil {
		return !ans.Stands
	}
	var re RemoteError
	if !errors.As(err, &re) {
		return false
	}
	// The gateway does not answer this question, as an older one does not, or
	// it does not know the worker. The owner's own session decides, as before.
	return d.sessionGone(cctx, owner)
}

// sessionGone is true when the gateway does not know the session, or it is
// offline.
func (d *Daemon) sessionGone(ctx context.Context, session string) bool {
	data, err := d.call(ctx, "query.agent", protocol.QueryAgent{SessionID: session})
	if err != nil {
		var re RemoteError
		return errors.As(err, &re) // "unknown agent": the session is gone
	}
	var r struct {
		Agent protocol.AgentView `json:"agent"`
	}
	if json.Unmarshal(data, &r) != nil {
		return false
	}
	return !r.Agent.Online
}

// adoptWorkerCaller records owner as the caller of one worker this machine
// holds, running or ended. It runs once the gateway let owner start or continue
// that worker. Only that worker moves: the hand-back and the messages of the
// other workers of the old caller keep the caller they name.
func (d *Daemon) adoptWorkerCaller(sessionID, owner string) {
	if w := d.workerBySession(sessionID); w != nil {
		d.wmu.Lock()
		w.owner = owner
		if w.info != nil {
			// Replace the value, never change it in place: a reader on another
			// goroutine may still hold the old one.
			info := *w.info
			info.Owner = owner
			w.info = &info
		}
		d.wmu.Unlock()
	}
	if err := d.st.setWorkerOwner(sessionID, owner); err != nil {
		d.Logf("worker %s: could not record its caller %s: %v", sessionID, owner, err)
	}
}
