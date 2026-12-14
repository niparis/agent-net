package gateway

// The delivery pipeline (decision 0057, docs/design/delivery-pipeline.md):
// the gateway stores changes, revisions and evidence, and routes ready steps
// assigned to graph nodes. A merge pass is refused until its required
// evidence has passed.

import (
	"context"

	"github.com/niparis/agent-net/internal/protocol"
)

// Page sizes of change.list.
const (
	changeListDefault = 25
	changeListMax     = 100
)

const changeColumns = `id, project, machine, branch, target_branch, base_commit, head_commit, uncommitted, revision, origin, caller, title, difficulty, state, merged_commit, created_at, updated_at, risk, sensitive_path, done`

// handleDelivery answers the delivery pipeline frames from a daemon.
func (g *Gateway) handleDelivery(ctx context.Context, nc *nodeConn, typ string, raw []byte) (any, bool, error) {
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
		data, err = g.store.ReconcileChange(nc.id, q)
	case protocol.FrameChangeSubmit:
		q, derr := decode[protocol.ChangeSubmitRequest](raw)
		if derr != nil {
			return nil, true, reject("bad %s", typ)
		}
		data, err = g.store.SubmitChange(nc.id, q)
		if q.WithWorkerNotice && q.Origin.Kind == protocol.OriginWorker {
			ctx = context.WithValue(ctx, handbackCallerKey{}, q.SessionID)
		}
	case protocol.FrameStepReport:
		q, derr := decode[protocol.StepReportRequest](raw)
		if derr != nil {
			return nil, true, reject("bad %s", typ)
		}
		data, err = g.store.ReportStep(nc.id, q)
	case protocol.FrameDeliveryOwnerAnswer:
		p, derr := decode[protocol.DeliveryOwnerAnswerFrame](raw)
		if derr != nil || !g.validToolOwner(nc, p.Owner) {
			return nil, true, reject("owner authority required")
		}
		if !p.WordsVerified {
			return nil, true, reject("owner_words were not verified: the owner must have typed them")
		}
		q := protocol.StepReportRequest{SessionID: p.Session, ChangeID: p.Request.Change, StepRef: p.Request.StepRef,
			Result: p.Request.Result, Commit: p.Request.Commit, Fields: p.Request.Fields, DoneBy: protocol.EvidenceByOwner, Note: p.Request.Note}
		data, err = g.store.ReportOwnerStep(nc.id, q, p.Request.OwnerWords)
	case protocol.FrameStepClaim:
		q, derr := decode[protocol.StepClaimRequest](raw)
		if derr != nil {
			return nil, true, reject("bad %s", typ)
		}
		data, err = g.store.ClaimStep(nc.id, q)
	case protocol.FrameChangeGet:
		q, derr := decode[protocol.ChangeGetRequest](raw)
		if derr != nil {
			return nil, true, reject("bad %s", typ)
		}
		data, err = g.store.GetChange(q.ChangeID)
	case protocol.FrameChangeList:
		q, derr := decode[protocol.ChangeListRequest](raw)
		if derr != nil {
			return nil, true, reject("bad %s", typ)
		}
		data, err = g.store.ListChanges(q)
	case protocol.FrameDeliveryNeedsPush:
		q, derr := decode[protocol.DeliveryNeedsPushRequest](raw)
		if derr != nil || q.Project == "" || len(q.Project) > protocol.ProjectMaxFieldLen {
			return nil, true, reject("bad %s", typ)
		}
		var needed bool
		needed, err = g.store.DeliveryNeedsPush(q.Project, nc.id, q.CallerSessionID)
		data = protocol.DeliveryNeedsPushResult{NeedsPush: needed}
	default:
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	if typ == protocol.FrameStepReport {
		q, derr := decode[protocol.StepReportRequest](raw)
		if derr == nil && q.SessionID != "" {
			g.recordSessionReport(q.SessionID)
		}
	}
	if typ == protocol.FrameDeliveryOwnerAnswer {
		p, derr := decode[protocol.DeliveryOwnerAnswerFrame](raw)
		if derr == nil && p.Session != "" {
			g.recordSessionReport(p.Session)
		}
	}
	if typ == protocol.FrameChangeSubmit || typ == protocol.FrameStepReport || typ == protocol.FrameDeliveryOwnerAnswer {
		g.dispatchStepTasks(ctx)
	}
	if typ == protocol.FrameStepReport || typ == protocol.FrameDeliveryOwnerAnswer {
		result := data.(protocol.StepReportResult)
		if node, err := g.store.SessionNode(result.Change.Change.Caller); err == nil && node != "" {
			g.dispatchPending(ctx, node, false)
		}
	}
	return data, true, nil
}
