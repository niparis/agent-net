package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The owner session frames (docs/design/start-sessions.md, build plan part 8).
// The gateway sends them to the machine that holds the project or session.
// That machine checks the owner flag again: it must name the owner
// pseudo-session of the sending machine, as the gateway saw it.
func (d *Daemon) sessionOwnerRelay(ctx context.Context, typ string, raw []byte) (any, error) {
	var p protocol.SessionOwnerRequest
	if json.Unmarshal(raw, &p) != nil {
		return nil, errors.New("bad session relay")
	}
	if err := d.checkOwnerRelay(ctx, p.Owner, p.FromNode); err != nil {
		return nil, err
	}
	if p.Requester != "" {
		ctx = context.WithValue(ctx, startRequesterKey{}, p.Requester)
	}
	switch typ {
	case protocol.FrameSessionOwnerProposalStart, protocol.FrameSessionOwnerProposalClone:
		if typ == protocol.FrameSessionOwnerProposalClone && p.Remote == "" {
			return nil, errors.New("clone relay needs a remote")
		}
		if typ == protocol.FrameSessionOwnerProposalStart && p.Remote != "" {
			return nil, errors.New("clone relay requires a supported clone frame")
		}
		p.CTOProposal = true
		p.TrustClaude = false
		p.FirstMessageByOwner = false
		// The frame carries no actor; only the CTO proposes.
		ctx = context.WithValue(context.WithValue(ctx, ctoActorKey{}, "cto"), ctoRelayedStartKey{}, true)
		return d.relayedStartPlan(d.sessionStartLocal(ctx, p.SessionStartRequest))
	case protocol.FrameSessionOwnerStart:
		if p.Remote != "" {
			return nil, errors.New("clone relay requires a supported clone frame")
		}
		return d.relayedStartPlan(d.sessionStartLocal(ctx, p.SessionStartRequest))
	case protocol.FrameSessionOwnerResume:
		if p.Restart {
			a, err := d.agentView(ctx, p.SessionID)
			if err != nil {
				return nil, err
			}
			return d.relayedStartPlan(d.restartSessionView(ctx, a, a.Online, p.TrustFolder, p.Yolo, p.Model))
		}
		return d.relayedStartPlan(d.sessionResumeLocal(ctx, p.SessionID, p.TrustFolder, p.Yolo, p.ResumeOffline, p.Model))
	case protocol.FrameSessionOwnerStop:
		return d.sessionStopLocal(ctx, p.SessionID)
	case protocol.FrameSessionOwnerGet:
		return d.relayedStartPlan(d.sessionStartGetLocal(p.StartID))
	}
	return nil, errors.New("unknown session relay")
}

// relayedStartPlan names this machine's login user in a start answer that
// another machine wraps for Enter. It is the user that machine's ssh logs in
// as, and it may differ from the asking machine's user. The user goes on the
// start itself too, because a start with no plan (Codex) still gets a result
// line that names the ssh target.
func (d *Daemon) relayedStartPlan(res protocol.StartedSession, err error) (protocol.StartedSession, error) {
	if err != nil {
		return res, err
	}
	user := loginUserName()
	res.User = user
	if res.EnterPlan != nil {
		plan := *res.EnterPlan
		plan.User = firstNonEmpty(plan.User, user)
		plan = d.stampHerdrVersion(plan)
		res.EnterPlan = &plan
	}
	return res, nil
}

func (d *Daemon) onSessionOwnerFrame(ctx context.Context, l *link, h protocol.Header, raw []byte) {
	data, err := d.sessionOwnerRelay(ctx, h.Type, raw)
	if res, eerr := protocol.EncodeResult(h.ID, data, err); eerr == nil {
		l.write(ctx, res)
	}
}

// checkOwnerRelay asks the gateway who the owner flag names. It must be the
// owner pseudo-session of the sending machine, never an agent or a worker.
func (d *Daemon) checkOwnerRelay(ctx context.Context, owner, fromNode string) error {
	no := errors.New("only the owner session of the sending machine may start, resume or stop a session")
	if owner == "" || fromNode == "" {
		return no
	}
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	a, err := d.agentView(cctx, owner)
	if err != nil {
		return errors.New("the owner session of the sending machine is not known to the gateway")
	}
	if a.NodeID != fromNode || !protocol.IsOwner(a.Harness) || a.Worker != nil {
		return no
	}
	return nil
}
