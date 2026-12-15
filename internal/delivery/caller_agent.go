package delivery

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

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
// The SQL below is written for two aliases: c is delivery_changes and s is the
// session that asks. x is an inner session.

// StepNodePrefix starts the gateway_state key "step_node:<change>/<node>" that
// says node did a node step of the change. A done step keeps no task, so this
// key and the open tasks are what OwnsOtherStepSQL reads. A slash cannot occur
// in a node name.
const StepNodePrefix = "step_node:"

// OwnsOtherStepSQL is true when session a owns a step of change c that is not
// a caller step, done or open: it is the project's merger, or the node that
// owns a node step of the change. Such a session does its own step. It is not
// handed the caller's steps, and may not act on them, so one session does not
// accept, test and merge the same change. The one exception is the lead
// session of the caller's agent while the caller's session is gone: it stands
// for the caller, and may close the change but not pass an approval. It uses
// a separate identity check that does not grant claim or pass rights.
func OwnsOtherStepSQL(a string) string {
	node := `COALESCE(` + a + `.repo_id,NULLIF(` + a + `.repo_project,''),` + a + `.announced_project)`
	return `(` + mergerSessionSQL(a) + `
 OR EXISTS(SELECT 1 FROM delivery_step_tasks o WHERE o.change_id=c.id AND o.owner_node NOT LIKE '/%' AND o.owner_node=` + node + `)
 OR EXISTS(SELECT 1 FROM gateway_state d WHERE d.key='` + StepNodePrefix + `'||c.id||'/'||` + node + `))`
}

// LiveSessionSQL is a session that can act on delivery steps.
var LiveSessionSQL = LiveSessionSQLFor("x")

// LiveSessionSQLFor writes the same check for another table alias.
func LiveSessionSQLFor(alias string) string {
	return alias + `.online=1 AND ` + alias + `.worker='' AND ` + alias + `.harness NOT IN ('owner','bot','cto')`
}

// Resolve each holder once per query so statements can be reused across passes.
const CallerHoldersSQL = `caller_leads(data) AS (VALUES(?)), holders AS MATERIALIZED (
 SELECT t.rowid AS task, CASE WHEN t.step IN ('accept','review') THEN COALESCE(
 (SELECT value FROM json_each((SELECT data FROM caller_leads)) WHERE key=c.caller),c.caller) ELSE c.caller END AS id
 FROM delivery_step_tasks t CROSS JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision)`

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

// The holder alias h is shared by task reads and the single-change check.
// Prefer the holder itself, then another live session of its agent.
const CallerHolderAgent = `COALESCE((SELECT a.agent_id FROM sessions a WHERE a.id=h.id),'')`

// CallerHolderGone is true when the session that holds the caller's step is no
// longer live. The agent's lead then stands for it, so a caller that is gone
// does not leave its steps with nobody who may act.
var CallerHolderGone = `NOT EXISTS(SELECT 1 FROM sessions hx WHERE hx.id=h.id AND ` + LiveSessionSQLFor("hx") + `)`

// CallerAgentLead is true when the session alias is the lead session of its
// agent. A merger is never the lead here: the merger does not judge its own
// change (decision 0208).
func CallerAgentLead(alias string) string {
	return `(SELECT la.lead_session FROM agents la WHERE la.id=` + alias + `.agent_id)=` + alias + `.id AND NOT ` + mergerSessionSQL(alias)
}

var CallerAgentSession = LiveSessionSQL + ` AND ` + CallerHolderAgent + `<>'' AND x.agent_id=` + CallerHolderAgent + ` AND NOT ` + OwnsOtherStepSQL("x")
var CallerHolderLive = `EXISTS(SELECT 1 FROM sessions x WHERE (x.id=h.id AND ` + LiveSessionSQL + `) OR (` + CallerAgentSession + `))`
var CallerLiveSession = `COALESCE((SELECT x.id FROM sessions x WHERE x.id=h.id AND ` + LiveSessionSQL + `),
 (SELECT x.id FROM sessions x WHERE ` + CallerAgentSession + ` ORDER BY x.last_seen DESC,x.id LIMIT 1))`
var CallerHolderActs = `(s.id=h.id OR (` + CallerHolderAgent + `<>'' AND s.agent_id=` + CallerHolderAgent + ` AND NOT ` + OwnsOtherStepSQL("s") + `))`

// sessionActsForCaller says whether a session may claim or report a step that
// the caller owns. The session that already holds the claim always may.
func SessionActsForCaller(q Querier, c protocol.Change, ref protocol.StepRef, session string, leads func(Querier, string) (map[string]string, error)) (bool, error) {
	var claimed string
	err := q.QueryRow(`SELECT claimed_by FROM delivery_step_tasks
		WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=?`,
		c.ID, c.Revision, ref.Step, ref.For, boolInt(ref.AfterMerge)).Scan(&claimed)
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
	var ok bool
	err = q.QueryRow(`WITH holder(id) AS (VALUES(?)) SELECT EXISTS(SELECT 1 FROM delivery_changes c, sessions s,holder h WHERE c.id=? AND s.id=? AND `+CallerHolderActs+`)`,
		holder.Session, c.ID, session).Scan(&ok)
	return ok, err
}

// sessionStandsForGoneCaller says whether a session may act for the caller of
// c on ref while the session that holds the step is no longer live. Such a
// session may close the change, but it still may not pass an approval.
func SessionStandsForGoneCaller(q Querier, c protocol.Change, ref protocol.StepRef, session string, leads func(Querier, string) (map[string]string, error)) (bool, error) {
	holder, err := ResolveCallerHolder(q, c.Caller, ref.Step, leads)
	if err != nil || holder.Session == "" {
		return false, err
	}
	var gone bool
	err = q.QueryRow(`WITH holder(id) AS (VALUES(?)) SELECT `+CallerHolderGone+` FROM delivery_changes c, holder h WHERE c.id=?`,
		holder.Session, c.ID).Scan(&gone)
	if err != nil || !gone {
		return false, err
	}
	var ok bool
	err = q.QueryRow(`WITH holder(id) AS (VALUES(?))
 SELECT EXISTS(SELECT 1 FROM delivery_changes c, sessions s, holder h
 WHERE c.id=? AND s.id=? AND `+LiveSessionSQLFor("s")+` AND (
 (`+CallerHolderAgent+`<>'' AND s.agent_id=`+CallerHolderAgent+` AND `+CallerAgentLead("s")+`)))`, holder.Session, c.ID, session).Scan(&ok)
	return ok, err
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
