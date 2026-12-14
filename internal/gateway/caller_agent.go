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

// waitingWorkAge writes an age in whole hours below two days, else in days.
func waitingWorkAge(d time.Duration) string {
	if d < 48*time.Hour {
		return fmt.Sprintf("%d hours", int(d/time.Hour))
	}
	return fmt.Sprintf("%d days", int(d/(24*time.Hour)))
}
