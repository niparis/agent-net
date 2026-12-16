package delivery

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	dbdelivery "github.com/niparis/agent-net/internal/db/delivery"
	"github.com/niparis/agent-net/internal/protocol"
)

// A step owned by the caller belongs to the caller's agent, not only to the
// session that submitted the change (decision 0148). Any live session of that
// agent may claim and report it. The accept and review of a change whose
// caller is a merger belong to the merger's parent in the Sessions tree
// (decision 0208): the merger tests and merges the change, so it does not
// judge it too. For those two steps the parent stands where the caller stands
// in every rule below.
//

// CallerHolder is the session that holds a caller's step, and whether it
// holds it as the merger's parent in the tree.
type CallerHolder struct {
	Session  string
	ByParent bool
}

func ResolveCallerHolder(q Querier, caller, step string, leads func(Querier, string) (map[string]string, error)) (h CallerHolder, err error) {
	h.Session = caller
	if step != protocol.StepAccept && step != protocol.StepReview {
		return
	}
	parents, err := leads(q, caller)
	if err != nil {
		return
	}
	if lead, ok := parents[caller]; ok {
		h.Session, h.ByParent = lead, true
	}
	return
}

type CallerLeadsKey struct{}

func CallerLeadsFromContext(ctx context.Context) []string {
	if leads, ok := ctx.Value(CallerLeadsKey{}).(string); ok {
		return []string{leads}
	}
	return nil
}

func CallerLeadsJSON(q Querier, leads func(Querier, string) (map[string]string, error), snapshot ...string) (string, error) {
	if len(snapshot) > 0 {
		return snapshot[0], nil
	}
	parents, err := leads(q, "")
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(parents)
	return string(data), err
}

// sessionActsForCaller says whether a session may claim or report a step that
// the caller owns. The session that already holds the claim always may.
func SessionActsForCaller(q Querier, c protocol.Change, ref protocol.StepRef, session string, leads func(Querier, string) (map[string]string, error)) (bool, error) {
	claimed, err := dbdelivery.StepClaimedBy(q, c.ID, c.Revision, ref.Step, ref.For, boolInt(ref.AfterMerge))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if claimed != "" && claimed == session {
		return true, nil
	}
	holder, err := ResolveCallerHolder(q, c.Caller, ref.Step, leads)
	if err != nil {
		return false, err
	}
	return dbdelivery.HolderActs(q, c.ID, holder.Session, session)
}

// sessionStandsForGoneCaller says whether a session may act for the caller of
// c on ref while the session that holds the step is no longer live. Such a
// session may close the change, but it still may not pass an approval.
func SessionStandsForGoneCaller(q Querier, c protocol.Change, ref protocol.StepRef, session string, leads func(Querier, string) (map[string]string, error)) (bool, error) {
	holder, err := ResolveCallerHolder(q, c.Caller, ref.Step, leads)
	if err != nil || holder.Session == "" {
		return false, err
	}
	gone, err := dbdelivery.HolderGone(q, c.ID, holder.Session)
	if err != nil || !gone {
		return false, err
	}
	return dbdelivery.LeadStandsFor(q, c.ID, holder.Session, session)
}

// callerStepRefusal refuses a session that does not hold the caller's step.
func CallerStepRefusal(q Querier, c protocol.Change, ref protocol.StepRef, leads func(Querier, string) (map[string]string, error)) error {
	holder, err := ResolveCallerHolder(q, c.Caller, ref.Step, leads)
	if err != nil {
		return err
	}
	if !holder.ByParent {
		return reject("%s is owned by the caller", ref)
	}
	return reject("%s of a merger's change is owned by the merger's lead", ref)
}
