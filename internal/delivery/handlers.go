package delivery

// The delivery frames a daemon sends: changes, steps, evidence and the one
// owner answer. The coordinator routes each to the store.

import (
	"context"
	"encoding/json"

	"github.com/niparis/agent-net/internal/protocol"
)

func decode[T any](raw []byte) (T, error) {
	var v T
	err := json.Unmarshal(raw, &v)
	return v, err
}

// HandleFrame answers the delivery pipeline frames from a daemon. validOwner
// says whether an owner id belongs to an online owner session on this node.
func (c *Coordinator) HandleFrame(ctx context.Context, nodeID, typ string, raw []byte, validOwner func(owner string) bool) (any, bool, error) {
	var (
		data any
		err  error
	)
	switch typ {
	case protocol.FrameChangeReconcile:
		q, derr := decode[protocol.ChangeReconcileRequest](raw)
		if derr != nil {
			return nil, true, reject("bad %s", typ)
		}
		data, err = c.store.ReconcileChange(nodeID, q)
	case protocol.FrameChangeSubmit:
		q, derr := decode[protocol.ChangeSubmitRequest](raw)
		if derr != nil {
			return nil, true, reject("bad %s", typ)
		}
		// The done notice follows the submit. The wait starts before the
		// change exists, so no other pass sends its steps first.
		handback := q.WithWorkerNotice && q.Origin.Kind == protocol.OriginWorker
		if handback {
			caller := q.SessionID
			// A replaced caller's steps go to its replacement.
			if live, ok, lerr := c.store.deps.LiveSession(c.store.db, caller); lerr == nil && ok {
				caller = live
			}
			c.expectHandback(q.Origin.SessionID, caller)
		}
		data, err = c.store.SubmitChange(nodeID, q)
		if handback && err != nil {
			c.dropHandback(q.Origin.SessionID)
		}
	case protocol.FrameStepReport:
		q, derr := decode[protocol.StepReportRequest](raw)
		if derr != nil {
			return nil, true, reject("bad %s", typ)
		}
		data, err = c.store.ReportStep(nodeID, q)
	case protocol.FrameDeliveryOwnerAnswer:
		p, derr := decode[protocol.DeliveryOwnerAnswerFrame](raw)
		if derr != nil || validOwner == nil || !validOwner(p.Owner) {
			return nil, true, reject("owner authority required")
		}
		if !p.WordsVerified {
			return nil, true, reject("owner_words were not verified: the owner must have typed them")
		}
		q := protocol.StepReportRequest{SessionID: p.Session, ChangeID: p.Request.Change, StepRef: p.Request.StepRef,
			Result: p.Request.Result, Commit: p.Request.Commit, Fields: p.Request.Fields, DoneBy: protocol.EvidenceByOwner, Note: p.Request.Note}
		data, err = c.store.ReportOwnerStep(nodeID, q, p.Request.OwnerWords)
	case protocol.FrameStepClaim:
		q, derr := decode[protocol.StepClaimRequest](raw)
		if derr != nil {
			return nil, true, reject("bad %s", typ)
		}
		data, err = c.store.ClaimStep(nodeID, q)
		if err == nil && q.Reviewer != "" {
			// The claim hides the task from the dispatch loop, so the reviewer
			// is told here, as the loop would have told its owner. A failure to
			// tell it does not undo the claim.
			m, nerr := c.store.DeliverReviewerTask(q.ChangeID, q.StepRef, q.Reviewer)
			if nerr != nil {
				c.logLine("error", "where", "reviewer step task message", "err", nerr)
			} else if m.ID != "" {
				c.dispatchNudge(ctx, m)
				c.logStepSent([]TaskTarget{{id: q.ChangeID, ref: q.StepRef}})
			}
		}
	case protocol.FrameChangeGet:
		q, derr := decode[protocol.ChangeGetRequest](raw)
		if derr != nil {
			return nil, true, reject("bad %s", typ)
		}
		data, err = c.store.GetChange(q.ChangeID)
	case protocol.FrameChangeList:
		q, derr := decode[protocol.ChangeListRequest](raw)
		if derr != nil {
			return nil, true, reject("bad %s", typ)
		}
		data, err = c.store.ListChanges(q)
	case protocol.FrameDeliveryNeedsPush:
		q, derr := decode[protocol.DeliveryNeedsPushRequest](raw)
		if derr != nil || q.Project == "" || len(q.Project) > protocol.ProjectMaxFieldLen {
			return nil, true, reject("bad %s", typ)
		}
		var needed bool
		needed, err = c.store.DeliveryNeedsPush(q.Project, nodeID, q.CallerSessionID)
		data = protocol.DeliveryNeedsPushResult{NeedsPush: needed}
	default:
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	if typ == protocol.FrameChangeSubmit || typ == protocol.FrameStepReport || typ == protocol.FrameDeliveryOwnerAnswer {
		c.dispatchStepTasks(ctx, protocol.Message{})
	}
	if typ == protocol.FrameStepReport || typ == protocol.FrameDeliveryOwnerAnswer {
		result := data.(protocol.StepReportResult)
		if c.deps.SessionNode != nil {
			if node, err := c.deps.SessionNode(result.Change.Change.Caller); err == nil && node != "" && c.deps.DispatchPending != nil {
				c.deps.DispatchPending(ctx, node, false)
			}
		}
	}
	return data, true, nil
}

// HandleTestRun stores one suite that a machine's test-run finished. A run is
// kept only for a session of the sending machine that holds a claim on a test
// step; any other run is dropped because no change can own it.
func (c *Coordinator) HandleTestRun(nodeID, typ string, raw []byte) (data any, ok bool, err error) {
	if typ != protocol.FrameNodeTestRun {
		return nil, false, nil
	}
	rec, err := decode[protocol.TestRun](raw)
	if err != nil || rec.SessionID == "" || rec.Command == "" {
		return nil, true, reject("bad node.test_run")
	}
	result, err := c.store.RecordTestRun(nodeID, rec)
	if err != nil {
		return nil, true, err
	}
	return result, true, nil
}
