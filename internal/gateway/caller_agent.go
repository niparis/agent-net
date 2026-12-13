package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A step owned by the caller belongs to the caller's agent, not only to the
// session that submitted the change (decision 0148). Any live session of that
// agent may claim and report it. When no session of the agent is live, the
// steps that waited past delivery.step_stuck wake the agent; if that fails the
// repo lead gets them. The lead may close a gone caller's change even while
// owning another step, but may not claim or pass the caller's steps then.
//
// The accept and review of a change whose caller is a merger belong to the
// merger's parent in the Sessions tree (decision 0208): the merger tests and
// merges the change, so it does not judge it too. For those two steps the
// parent stands where the caller stands in every rule below.
//
// The SQL below is written for two aliases: c is delivery_changes and s is the
// session that asks. x is an inner session.

// callerEscalationPrefix starts the gateway_state key of one caller agent (or
// caller session without an agent) that has steps waiting past the stuck limit
// and no live session. The value says whether the repo lead may act on the
// steps ('1') or the agent was only woken ('0'); updated_at is when the wake
// was tried.
const callerEscalationPrefix = "caller_escalation:"

// stepNodePrefix starts the gateway_state key "step_node:<change>/<node>" that
// says node did a node step of the change. A done step keeps no task, so this
// key and the open tasks are what ownsOtherStepSQL reads. A slash cannot occur
// in a node name.
const stepNodePrefix = "step_node:"

// ownsOtherStepSQL is true when session a owns a step of change c that is not
// a caller step, done or open: it is the project's merger, or the node that
// owns a node step of the change. Such a session does its own step. It is not
// handed the caller's steps, and may not act on them, so one session does not
// accept, test and merge the same change. The one exception is the lead
// session of the caller's agent while the caller's session is gone: it stands
// for the caller, and may close the change but not pass an approval. It uses
// a separate identity check that does not grant claim or pass rights.
func ownsOtherStepSQL(a string) string {
	node := `COALESCE(` + a + `.repo_id,NULLIF(` + a + `.repo_project,''),` + a + `.announced_project)`
	return `(` + mergerSessionSQL(a) + `
 OR EXISTS(SELECT 1 FROM delivery_step_tasks o WHERE o.change_id=c.id AND o.owner_node NOT LIKE '/%' AND o.owner_node=` + node + `)
 OR EXISTS(SELECT 1 FROM gateway_state d WHERE d.key='` + stepNodePrefix + `'||c.id||'/'||` + node + `))`
}

// liveSessionSQL is a session that can act on delivery steps.
var liveSessionSQL = liveSessionSQLFor("x")

// liveSessionSQLFor writes the same check for another table alias.
func liveSessionSQLFor(alias string) string {
	return alias + `.online=1 AND ` + alias + `.worker='' AND ` + alias + `.harness NOT IN ('owner','bot','cto')`
}

// Resolve each holder once per query so statements can be reused across passes.
const callerHoldersSQL = `caller_leads(data) AS (VALUES(?)), holders AS MATERIALIZED (
 SELECT t.rowid AS task, CASE WHEN t.step IN ('accept','review') THEN COALESCE(
 (SELECT value FROM json_each((SELECT data FROM caller_leads)) WHERE key=c.caller),c.caller) ELSE c.caller END AS id
 FROM delivery_step_tasks t CROSS JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision)`

type callerHolder struct {
	session  string
	byParent bool
}

type mergerLeads map[string]string

// loadMergerLeads uses the same tree as the session view, then checks all
// candidate parents together so the number of reads does not grow per merger.
func loadMergerLeads(q deliveryQuerier, caller string) (mergerLeads, error) {
	query := `SELECT DISTINCT s.id,COALESCE(s.agent_id,''),COALESCE(s.repo_id,'')
		FROM delivery_step_tasks t CROSS JOIN delivery_changes c ON c.id=t.change_id
		JOIN sessions s ON s.id=c.caller LEFT JOIN agents a ON a.id=s.agent_id
		WHERE t.step IN ('accept','review') AND (COALESCE(a.role,'')='merger' OR EXISTS(SELECT 1 FROM repos r WHERE r.merger_session=s.id))`
	var args []any
	if caller != "" {
		query = `SELECT s.id,COALESCE(s.agent_id,''),COALESCE(s.repo_id,'') FROM sessions s
			LEFT JOIN agents a ON a.id=s.agent_id WHERE s.id=?
			AND (COALESCE(a.role,'')='merger' OR EXISTS(SELECT 1 FROM repos r WHERE r.merger_session=s.id))`
		args = append(args, caller)
	}
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	var mergers []placeSession
	for rows.Next() {
		var p placeSession
		if err := rows.Scan(&p.id, &p.agent, &p.repo); err != nil {
			rows.Close()
			return nil, err
		}
		mergers = append(mergers, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	parents := mergerLeads{}
	if len(mergers) == 0 {
		return parents, nil
	}
	// The rule of sessionLeadQ on one read of the tree, shared by all mergers.
	tree, err := loadPlaceGraph(q)
	if err != nil {
		return nil, err
	}
	for _, merger := range mergers {
		parents[merger.id], _ = sessionParent(merger, tree)
	}
	data, err := json.Marshal(parents)
	if err != nil {
		return nil, err
	}
	var validated string
	err = q.QueryRow(`SELECT json_group_object(j.key,COALESCE(s.id,'')) FROM json_each(?) j
		LEFT JOIN sessions s ON s.id=j.value AND s.worker='' AND s.harness NOT IN ('owner','bot','cto')`, string(data)).Scan(&validated)
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal([]byte(validated), &parents)
	return parents, err
}

func resolveCallerHolder(q deliveryQuerier, caller, step string) (h callerHolder, err error) {
	h.session = caller
	if step != protocol.StepAccept && step != protocol.StepReview {
		return
	}
	var leads mergerLeads
	leads, err = loadMergerLeads(q, caller)
	if err != nil {
		return
	}
	if lead, ok := leads[caller]; ok {
		h.session, h.byParent = lead, true
	}
	return
}

type callerLeadsKey struct{}

func callerLeadsFromContext(ctx context.Context) []string {
	if leads, ok := ctx.Value(callerLeadsKey{}).(string); ok {
		return []string{leads}
	}
	return nil
}

func callerLeadsJSON(q deliveryQuerier, snapshot ...string) (string, error) {
	if len(snapshot) > 0 {
		return snapshot[0], nil
	}
	leads, err := loadMergerLeads(q, "")
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(leads)
	return string(data), err
}

// The holder alias h is shared by task reads and the single-change check.
// Prefer the holder itself, then another live session of its agent.
// Offer the repo lead the work only after escalation and while the owner is offline.
const callerHolderAgent = `COALESCE((SELECT a.agent_id FROM sessions a WHERE a.id=h.id),'')`

var callerOwnerKey = `COALESCE(NULLIF(` + callerHolderAgent + `,''),h.id)`

// callerHolderGone is true when the session that holds the caller's step is no
// longer live. The agent's lead then stands for it, so a caller that is gone
// does not leave its steps with nobody who may act.
var callerHolderGone = `NOT EXISTS(SELECT 1 FROM sessions hx WHERE hx.id=h.id AND ` + liveSessionSQLFor("hx") + `)`

// callerAgentLead is true when the session alias is the lead session of its
// agent. A merger is never the lead here: the merger does not judge its own
// change (decision 0208).
func callerAgentLead(alias string) string {
	return `(SELECT la.lead_session FROM agents la WHERE la.id=` + alias + `.agent_id)=` + alias + `.id AND NOT ` + mergerSessionSQL(alias)
}

var callerAgentSession = liveSessionSQL + ` AND ` + callerHolderAgent + `<>'' AND x.agent_id=` + callerHolderAgent + ` AND NOT ` + ownsOtherStepSQL("x")
var callerHolderLive = `EXISTS(SELECT 1 FROM sessions x WHERE (x.id=h.id AND ` + liveSessionSQL + `) OR (` + callerAgentSession + `))`
var callerLiveSession = `COALESCE((SELECT x.id FROM sessions x WHERE x.id=h.id AND ` + liveSessionSQL + `),
 (SELECT x.id FROM sessions x WHERE ` + callerAgentSession + ` ORDER BY x.last_seen DESC,x.id LIMIT 1))`
var repoLeadAgentSQL = `(` + repoTopAgentOfSQL("c.project") + `)`
var callerLeadOffered = `EXISTS(SELECT 1 FROM gateway_state e WHERE e.value='1' AND e.key='` + callerEscalationPrefix + `' || ` + callerOwnerKey + `)`
var callerOfferedSession = `COALESCE(` + callerLiveSession + `,(SELECT x.id FROM sessions x JOIN agents la ON la.id=x.agent_id WHERE ` + callerLeadOffered + ` AND x.agent_id=` + repoLeadAgentSQL + ` AND ` + liveSessionSQL + ` AND NOT ` + ownsOtherStepSQL("x") + `
 AND la.role<>'merger' AND la.lead_session=x.id ORDER BY x.last_seen DESC,x.id LIMIT 1))`
var callerHolderActs = `(s.id=h.id OR (` + callerHolderAgent + `<>'' AND s.agent_id=` + callerHolderAgent + ` AND NOT ` + ownsOtherStepSQL("s") + `) OR
 (` + callerLeadOffered + ` AND NOT ` + callerHolderLive + ` AND s.agent_id=` + repoLeadAgentSQL + ` AND NOT ` + ownsOtherStepSQL("s") + ` AND
 (SELECT la.lead_session FROM agents la WHERE la.id=s.agent_id)=s.id))`

// sessionActsForCaller says whether a session may claim or report a step that
// the caller owns. The session that already holds the claim always may.
func sessionActsForCaller(q deliveryQuerier, c protocol.Change, ref protocol.StepRef, session string) (bool, error) {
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
	holder, err := resolveCallerHolder(q, c.Caller, ref.Step)
	if err != nil {
		return false, err
	}
	var ok bool
	err = q.QueryRow(`WITH holder(id) AS (VALUES(?)) SELECT EXISTS(SELECT 1 FROM delivery_changes c, sessions s,holder h WHERE c.id=? AND s.id=? AND `+callerHolderActs+`)`,
		holder.session, c.ID, session).Scan(&ok)
	return ok, err
}

// sessionStandsForGoneCaller says whether a session may act for the caller of
// c on ref while the session that holds the step is no longer live. Such a
// session may close the change, but it still may not pass an approval.
func sessionStandsForGoneCaller(q deliveryQuerier, c protocol.Change, ref protocol.StepRef, session string) (bool, error) {
	holder, err := resolveCallerHolder(q, c.Caller, ref.Step)
	if err != nil || holder.session == "" {
		return false, err
	}
	var gone bool
	err = q.QueryRow(`WITH holder(id) AS (VALUES(?)) SELECT `+callerHolderGone+` FROM delivery_changes c, holder h WHERE c.id=?`,
		holder.session, c.ID).Scan(&gone)
	if err != nil || !gone {
		return false, err
	}
	var ok bool
	err = q.QueryRow(`WITH holder(id) AS (VALUES(?))
 SELECT EXISTS(SELECT 1 FROM delivery_changes c, sessions s, holder h
 WHERE c.id=? AND s.id=? AND `+liveSessionSQLFor("s")+` AND (
 (`+callerHolderAgent+`<>'' AND s.agent_id=`+callerHolderAgent+` AND `+callerAgentLead("s")+`)
 OR (`+callerLeadOffered+` AND NOT `+callerHolderLive+` AND s.agent_id=`+repoLeadAgentSQL+`
 AND `+callerAgentLead("s")+`)))`, holder.session, c.ID, session).Scan(&ok)
	return ok, err
}

// callerStepRefusal refuses a session that does not hold the caller's step.
func callerStepRefusal(q deliveryQuerier, c protocol.Change, ref protocol.StepRef) error {
	holder, err := resolveCallerHolder(q, c.Caller, ref.Step)
	if err != nil {
		return err
	}
	if !holder.byParent {
		return reject("%s is owned by the caller", ref)
	}
	return reject("%s of a merger's change is owned by the merger's lead", ref)
}

// waitingCallerTask is one unclaimed caller step that has no live owner.
type waitingCallerTask struct {
	changeID, title, project, caller, ownerKey string
	ref                                        protocol.StepRef
	createdAt                                  int64
}

// unownedCallerTasks lists the ready caller steps that nobody claimed since
// cutoff and that have no live owner, oldest first.
func (s *Store) unownedCallerTasks(cutoff int64, snapshot ...string) ([]waitingCallerTask, error) {
	leads, err := callerLeadsJSON(s.db, snapshot...)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`WITH `+callerHoldersSQL+` SELECT t.change_id,c.title,c.project,h.id,`+callerOwnerKey+`,t.step,t.for_step,t.after_merge,t.created_at
		FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
		JOIN holders h ON h.task=t.rowid
		WHERE `+stepNotWaitingSQL+` AND t.claimed_by='' AND t.owner_node=?
		AND ((t.after_merge=0 AND c.state='open') OR (t.after_merge=1 AND c.state='merged'))
		AND c.caller<>'' AND t.created_at<=? AND NOT `+callerHolderLive+`
		ORDER BY t.created_at,t.change_id,t.rowid`, leads, s.now().Unix(), callerTaskOwner, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []waitingCallerTask
	for rows.Next() {
		var t waitingCallerTask
		var after int
		if err := rows.Scan(&t.changeID, &t.title, &t.project, &t.caller, &t.ownerKey, &t.ref.Step, &t.ref.For, &after, &t.createdAt); err != nil {
			return nil, err
		}
		t.ref.AfterMerge = after != 0
		out = append(out, t)
	}
	return out, rows.Err()
}

// escalateCallerSteps handles caller steps that waited past the stuck limit
// with no live session of the caller's agent. It wakes the agent once with the
// list of its waiting steps. When that cannot be done, or the agent has not
// come online when the wake window ends, the repo lead may act on them.
func (g *Gateway) escalateCallerSteps(ctx context.Context, stuckLimit time.Duration) {
	if stuckLimit <= 0 {
		return
	}
	now := g.store.now()
	tasks, err := g.store.unownedCallerTasks(now.Add(-stuckLimit).Unix(), callerLeadsFromContext(ctx)...)
	if err != nil {
		g.logLine("error", "where", "unowned caller steps", "err", err)
		return
	}
	var keys []string
	groups := map[string][]waitingCallerTask{}
	for _, t := range tasks {
		if _, ok := groups[t.ownerKey]; !ok {
			keys = append(keys, t.ownerKey)
		}
		groups[t.ownerKey] = append(groups[t.ownerKey], t)
	}
	// An owner that is live again, or has nothing waiting, starts clean.
	if err := g.store.dropCallerEscalations(keys); err != nil {
		g.logLine("error", "where", "caller escalations cleanup", "err", err)
		return
	}
	for _, key := range keys {
		// A merger's step with no parent has nobody to wake or to offer to.
		if key == "" {
			continue
		}
		var value string
		var wokenAt int64
		err := g.store.db.QueryRow(`SELECT value,updated_at FROM gateway_state WHERE key=?`, callerEscalationPrefix+key).Scan(&value, &wokenAt)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			g.wakeCallerAgent(ctx, key, groups[key])
		case err != nil:
			g.logLine("error", "where", "caller escalation read", "err", err)
		case value == "0" && now.Sub(time.Unix(0, wokenAt)) >= wakeTimeout:
			if err := stateSet(g.store.db, callerEscalationPrefix+key, "1", wokenAt); err != nil {
				g.logLine("error", "where", "caller escalation offer", "err", err)
			}
		}
	}
}

// dropCallerEscalations forgets every key but keep: an owner that is live
// again, or has nothing waiting, starts clean.
func (s *Store) dropCallerEscalations(keep []string) error {
	marks := strings.TrimSuffix(strings.Repeat("?,", len(keep)), ",")
	args := []any{callerEscalationPrefix + "*"}
	for _, k := range keep {
		args = append(args, callerEscalationPrefix+k)
	}
	_, err := s.db.Exec(`DELETE FROM gateway_state WHERE key GLOB ? AND key NOT IN (`+marks+`)`, args...)
	return err
}

// wakeCallerAgent sends the list of waiting steps to the best offline session
// of the owner, which wakes it the way any message does. The attempt is
// recorded once. No session to wake, or no wake started, offers the steps to
// the repo lead at once.
func (g *Gateway) wakeCallerAgent(ctx context.Context, key string, tasks []waitingCallerTask) {
	now := g.store.now()
	// A session that is online but owns another step of the change (it is the
	// merger, say) may not act on these steps. The agent is still not offline,
	// so "no session of yours was online" would be false.
	var live bool
	if err := g.store.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions x WHERE (x.id=? OR x.agent_id=?) AND `+liveSessionSQL+`)`, key, key).Scan(&live); err != nil {
		g.logLine("error", "where", "caller agent live check", "err", err)
		return
	}
	if live {
		// Nobody can be woken, and the live session may not act on the steps,
		// so the repo lead may act on them at once.
		if err := stateSet(g.store.db, callerEscalationPrefix+key, "1", now.UnixNano()); err != nil {
			g.logLine("error", "where", "caller escalation write", "err", err)
		}
		return
	}
	var target string
	err := g.store.db.QueryRow(`SELECT s.id FROM sessions s JOIN delivery_changes c ON c.id=?
		WHERE s.online=0 AND s.worker='' AND s.harness IN ('claude','codex','opencode','agy') AND s.archived_at=0 AND s.replaced_by=''
		AND s.wake_failed_at=0
		AND (s.id=? OR (s.agent_id=? AND NOT `+ownsOtherStepSQL("s")+`))
		ORDER BY CASE WHEN s.id=? THEN 0 ELSE 1 END,s.last_seen DESC,s.id LIMIT 1`,
		tasks[0].changeID, tasks[0].caller, key, tasks[0].caller).Scan(&target)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		g.logLine("error", "where", "caller agent wake target", "err", err)
		return
	}
	started := false
	if target != "" {
		m := protocol.Message{
			ID: protocol.NewID("m"), ConversationID: protocol.NewID("c"),
			From: "agent-net", FromName: "agent-net", FromHarness: "agent-net", To: target,
			Type: protocol.TypeNotification, Body: callerWakeBody(tasks, now),
			IdempotencyKey: fmt.Sprintf("delivery:agentwake:%s:%d", key, now.Unix()),
			CreatedAt:      now.UTC(), ExpiresAt: now.Add(protocol.DefaultTTL).UTC(), State: protocol.StateStored,
		}
		if _, err := g.store.db.Exec(`INSERT OR IGNORE INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
			VALUES(?,?,?,?,?,?,?,0,?,?,?,?)`, m.ID, m.ConversationID, m.ParentID, m.From, m.To, m.Type, m.Body,
			m.IdempotencyKey, m.CreatedAt.UnixNano(), m.ExpiresAt.UnixNano(), m.State); err != nil {
			g.logLine("error", "where", "caller agent wake message", "err", err)
			return
		}
		g.store.logMessage(m)
		started = g.dispatch(ctx, m) || g.wakeInFlight(target)
	}
	offered := "0"
	if !started {
		offered = "1"
	}
	if err := stateSet(g.store.db, callerEscalationPrefix+key, offered, now.UnixNano()); err != nil {
		g.logLine("error", "where", "caller escalation write", "err", err)
	}
}

// callerWakeBody lists the steps that wait for the owner, oldest first.
func callerWakeBody(tasks []waitingCallerTask, now time.Time) string {
	const shown = 20
	var b strings.Builder
	fmt.Fprintf(&b, "[agent-net waiting steps]\n%d delivery steps wait for you and no session of yours was online. Claim and report each one:\n", len(tasks))
	for i, t := range tasks {
		if i == shown {
			fmt.Fprintf(&b, "- and %d more\n", len(tasks)-shown)
			break
		}
		title := protocol.NeutralizeMarkers(t.title)
		if title == "" {
			title = t.changeID
		}
		fmt.Fprintf(&b, "- %s (%s): %s, waiting %s\n", title, t.changeID, t.ref.String(), formatAge(now.Sub(time.Unix(t.createdAt, 0))))
	}
	return strings.TrimRight(b.String(), "\n")
}

// waitingWorkAfter is how long finished work may wait with no live owner
// before the gateway logs a line for its project.
const waitingWorkAfter = 24 * time.Hour

const waitingWorkRef = "waiting-work:"

// syncWaitingWorkAsks logs one line per project for finished changes that wait
// with no live owner. The log line is written when a project's text starts or
// changes, not on every read that still finds the same wait.
func (g *Gateway) syncWaitingWorkAsks(snapshot ...string) {
	s := g.store
	now := s.now()
	tasks, err := s.unownedCallerTasks(now.Add(-waitingWorkAfter).Unix(), snapshot...)
	if err != nil {
		g.logLine("error", "where", "waiting work", "err", err)
		return
	}
	type project struct {
		changes map[string]bool
		steps   map[string]bool
		oldest  int64
	}
	byProject := map[string]*project{}
	var names []string
	for _, t := range tasks {
		p := byProject[t.project]
		if p == nil {
			p = &project{changes: map[string]bool{}, steps: map[string]bool{}, oldest: t.createdAt}
			byProject[t.project] = p
			names = append(names, t.project)
		}
		// A step handed out with its partner shares the change; only the
		// first one, the one that is ready, names the wait.
		if !p.changes[t.changeID] {
			p.steps[t.ref.String()] = true
		}
		p.changes[t.changeID] = true
		if t.createdAt < p.oldest {
			p.oldest = t.createdAt
		}
	}
	sort.Strings(names)
	seen := map[string]bool{}
	complete := true
	for _, name := range names {
		p := byProject[name]
		lead, err := s.repoLeadLiveness(name)
		if err != nil {
			g.logLine("error", "where", "waiting work lead", "err", err)
			complete = false
			continue
		}
		changes := "changes"
		if len(p.changes) == 1 {
			changes = "change"
		}
		step := "steps"
		if len(p.steps) == 1 {
			for k := range p.steps {
				step = k
			}
		}
		text := fmt.Sprintf("%s: %d finished %s waiting for %s, oldest %s, %s", name, len(p.changes), changes, step,
			waitingWorkAge(now.Sub(time.Unix(p.oldest, 0))), lead)
		seen[name] = true
		if g.waitingLog.line(name, text) {
			g.logLine("delivery.waiting_work", "project", name, "text", text)
		}
	}
	if complete {
		g.waitingLog.keep(seen)
	}
}

// repoLeadLiveness says in a few words whether the repo's lead has a live session.
func (s *Store) repoLeadLiveness(repo string) (string, error) {
	lead, err := repoTopAgentQ(s.db, repo)
	if err != nil {
		return "", err
	}
	if lead == "" {
		return "no lead", nil
	}
	var live bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions x JOIN agents a ON a.id=x.agent_id WHERE `+liveSessionSQL+` AND x.agent_id=? AND a.role<>'merger')`, lead).Scan(&live); err != nil {
		return "", err
	}
	if live {
		return "lead online", nil
	}
	return "lead offline", nil
}

// waitingWorkAge writes an age in whole hours below two days, else in days.
func waitingWorkAge(d time.Duration) string {
	if d < 48*time.Hour {
		return fmt.Sprintf("%d hours", int(d/time.Hour))
	}
	return fmt.Sprintf("%d days", int(d/(24*time.Hour)))
}
