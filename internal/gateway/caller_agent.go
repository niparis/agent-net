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
// repo lead gets them.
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
// owns a node step of the change. Such a session does its own step. It is
// never handed the caller's steps, and may not act on them, so one session
// does not accept, test and merge the same change. It uses the same identity
// checks as the step dispatch.
func ownsOtherStepSQL(a string) string {
	node := `COALESCE(` + a + `.repo_id,NULLIF(` + a + `.repo_project,''),` + a + `.announced_project)`
	return `(` + mergerSessionSQL(a) + `
 OR EXISTS(SELECT 1 FROM delivery_step_tasks o WHERE o.change_id=c.id AND o.owner_node NOT LIKE '/%' AND o.owner_node=` + node + `)
 OR EXISTS(SELECT 1 FROM gateway_state d WHERE d.key='` + stepNodePrefix + `'||c.id||'/'||` + node + `))`
}

// liveSessionSQL is a session that can act on delivery steps.
const liveSessionSQL = `x.online=1 AND x.worker='' AND x.harness NOT IN ('owner','bot','cto')`

// callerSQL is the SQL expression for the session that holds the caller's steps
// of change c. It is c.caller, except where callerSQLFor finds merger callers.
type callerSQL string

const submittingCallerSQL callerSQL = `c.caller`

// mergerCallerSQL is true when the caller of change c is a merger session: a
// registered merger, or one an earlier registration gave the merger role.
const mergerCallerSQL = `EXISTS(SELECT 1 FROM sessions ms LEFT JOIN agents ma ON ma.id=ms.agent_id WHERE ms.id=c.caller
 AND (ma.role='merger' OR EXISTS(SELECT 1 FROM repos mr WHERE mr.merger_session=ms.id)))`

// changeCallerSQL is the callerSQL of one step of one change. Only the two
// constant step names reach the SQL.
func changeCallerSQL(q deliveryQuerier, changeID, step string) (callerSQL, error) {
	switch step {
	case protocol.StepAccept, protocol.StepReview:
		return callerSQLFor(q, "'"+step+"'", changeID)
	}
	return submittingCallerSQL, nil
}

// callerSQLFor builds the callerSQL for the step named by the SQL expression
// step. changeID narrows the read to one change; "" reads every change with an
// open accept or review task. A merger with no parent that can act gets an
// empty holder, which no session matches.
//
// The parent comes from the Sessions tree, which is computed in Go, so it goes
// into the SQL as a literal. It is read only when a merger's step is open.
func callerSQLFor(q deliveryQuerier, step, changeID string) (callerSQL, error) {
	query, args := `SELECT DISTINCT c.caller FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id
		WHERE t.step IN ('accept','review') AND `+mergerCallerSQL, []any{}
	if changeID != "" {
		query, args = `SELECT c.caller FROM delivery_changes c WHERE c.id=? AND `+mergerCallerSQL, []any{changeID}
	}
	rows, err := q.Query(query, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var mergers []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
		mergers = append(mergers, id)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if err := rows.Close(); err != nil {
		return "", err
	}
	if len(mergers) == 0 {
		return submittingCallerSQL, nil
	}
	// The rule of sessionLeadQ on one read of the tree: sessionLeadQ also loads
	// the whole session row, which costs too much for every dispatch.
	tree, err := loadPlaceGraph(q)
	if err != nil {
		return "", err
	}
	parents := map[string]string{}
	for _, merger := range mergers {
		place := placeSession{id: merger}
		if err := q.QueryRow(`SELECT COALESCE(agent_id,''),COALESCE(repo_id,'') FROM sessions WHERE id=?`, merger).Scan(&place.agent, &place.repo); err != nil {
			return "", err
		}
		parent, _ := sessionParent(place, tree)
		// The CTO at the top of the tree is no project lead.
		var lead string
		err = q.QueryRow(`SELECT id FROM sessions WHERE id=? AND worker='' AND harness NOT IN ('owner','bot','cto')`, parent).Scan(&lead)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		parents[merger] = lead
	}
	encoded, err := json.Marshal(parents)
	if err != nil {
		return "", err
	}
	literal := "'" + strings.ReplaceAll(string(encoded), "'", "''") + "'"
	return callerSQL(`CASE WHEN ` + step + ` IN ('accept','review') THEN COALESCE(json_extract(` + literal +
		`,'$."'||c.caller||'"'),c.caller) ELSE c.caller END`), nil
}

// agent is the agent of the holding session, if it has one.
func (h callerSQL) agent() string {
	return `COALESCE((SELECT a.agent_id FROM sessions a WHERE a.id=` + string(h) + `),'')`
}

// ownerKey names who owns the caller's steps: the agent, or the session when it
// has no agent.
func (h callerSQL) ownerKey() string {
	return `COALESCE(NULLIF(` + h.agent() + `,''),` + string(h) + `)`
}

// agentSession is a live session of the holder's agent that may act on the
// caller's steps: it owns no other step of the change.
func (h callerSQL) agentSession() string {
	return liveSessionSQL + ` AND ` + h.agent() + `<>'' AND x.agent_id=` + h.agent() + ` AND NOT ` + ownsOtherStepSQL("x")
}

// ownerLive is true when a live session owns the caller's steps.
func (h callerSQL) ownerLive() string {
	return `EXISTS(SELECT 1 FROM sessions x WHERE (x.id=` + string(h) + ` AND ` + liveSessionSQL + `) OR (` + h.agentSession() + `))`
}

// liveSession is the one live session of the owner that gets the work: the
// holder itself, else its agent's most recently seen session.
func (h callerSQL) liveSession() string {
	return `COALESCE((SELECT x.id FROM sessions x WHERE x.id=` + string(h) + ` AND ` + liveSessionSQL + `),
 (SELECT x.id FROM sessions x WHERE ` + h.agentSession() + ` ORDER BY x.last_seen DESC,x.id LIMIT 1))`
}

// repoLeadAgentSQL is the agent that leads the change's repo.
var repoLeadAgentSQL = `(` + repoTopAgentOfSQL("c.project") + `)`

// leadOffered is true when the owner's steps were offered to the lead.
func (h callerSQL) leadOffered() string {
	return `EXISTS(SELECT 1 FROM gateway_state e WHERE e.value='1' AND e.key='` + callerEscalationPrefix + `'||` + h.ownerKey() + `)`
}

// offeredSession is the one session a ready caller step is sent to: the owner,
// else the one live lead session that gets offered steps. A pinned lead session
// is the only one.
func (h callerSQL) offeredSession() string {
	return `COALESCE(` + h.liveSession() + `,(SELECT x.id FROM sessions x JOIN agents la ON la.id=x.agent_id WHERE ` + h.leadOffered() + ` AND x.agent_id=` + repoLeadAgentSQL + ` AND ` + liveSessionSQL + ` AND NOT ` + ownsOtherStepSQL("x") + `
 AND la.role<>'merger' AND la.lead_session=x.id ORDER BY x.last_seen DESC,x.id LIMIT 1))`
}

// acts says that session s may claim and report the caller's steps of change c:
// the holder, any session of its agent, or the repo lead once the steps were
// offered to it.
func (h callerSQL) acts() string {
	return `(s.id=` + string(h) + ` OR (` + h.agent() + `<>'' AND s.agent_id=` + h.agent() + ` AND NOT ` + ownsOtherStepSQL("s") + `) OR
 (` + h.leadOffered() + ` AND NOT ` + h.ownerLive() + ` AND s.agent_id=` + repoLeadAgentSQL + ` AND NOT ` + ownsOtherStepSQL("s") + `
 AND (SELECT la.lead_session FROM agents la WHERE la.id=s.agent_id)=s.id))`
}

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
	holder, err := changeCallerSQL(q, c.ID, ref.Step)
	if err != nil {
		return false, err
	}
	var ok bool
	err = q.QueryRow(`SELECT EXISTS(SELECT 1 FROM delivery_changes c, sessions s WHERE c.id=? AND s.id=? AND `+holder.acts()+`)`,
		c.ID, session).Scan(&ok)
	return ok, err
}

// callerStepRefusal refuses a session that does not hold the caller's step.
func callerStepRefusal(q deliveryQuerier, c protocol.Change, ref protocol.StepRef) error {
	holder, err := changeCallerSQL(q, c.ID, ref.Step)
	if err != nil {
		return err
	}
	if holder == submittingCallerSQL {
		return reject("%s is owned by the caller", ref)
	}
	return reject("%s of a merger's change is owned by the merger's lead. With no live lead, the merger names a reviewer with agent_step_claim", ref)
}

// waitingCallerTask is one unclaimed caller step that has no live owner.
type waitingCallerTask struct {
	changeID, title, project, caller, ownerKey string
	ref                                        protocol.StepRef
	createdAt                                  int64
}

// unownedCallerTasks lists the ready caller steps that nobody claimed since
// cutoff and that have no live owner, oldest first.
func (s *Store) unownedCallerTasks(cutoff int64) ([]waitingCallerTask, error) {
	holder, err := callerSQLFor(s.db, "t.step", "")
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT t.change_id,c.title,c.project,`+string(holder)+`,`+holder.ownerKey()+`,t.step,t.for_step,t.after_merge,t.created_at
		FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
		WHERE `+s.stepNotWaitingAt()+` AND t.claimed_by='' AND t.owner_node=?
		AND ((t.after_merge=0 AND c.state='open') OR (t.after_merge=1 AND c.state='merged'))
		AND c.caller<>'' AND t.created_at<=? AND NOT `+holder.ownerLive()+`
		ORDER BY t.created_at,t.change_id,t.rowid`, callerTaskOwner, cutoff)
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
	tasks, err := g.store.unownedCallerTasks(now.Add(-stuckLimit).Unix())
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
		WHERE s.online=0 AND s.worker='' AND s.harness IN ('claude','codex','opencode') AND s.archived_at=0 AND s.replaced_by=''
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
// before the Desk shows a line for its project.
const waitingWorkAfter = 24 * time.Hour

const waitingWorkRef = "waiting-work:"

// syncWaitingWorkAsks keeps one Desk line per project for finished changes that
// wait with no live owner, and closes it when the count reaches zero. The
// line is updated in place. A line the owner dismissed stays quiet for a day.
// The log line is written when a project's text starts or changes, not on
// every read that still finds the same wait.
func (g *Gateway) syncWaitingWorkAsks() {
	s := g.store
	now := s.now()
	tasks, err := s.unownedCallerTasks(now.Add(-waitingWorkAfter).Unix())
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
