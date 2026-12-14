package delivery

// The caller's own steps wait for the caller's agent, not only for the session
// that submitted the change. When no session of the agent is live, the
// coordinator wakes the agent; if that fails the repo lead may act. It also
// logs a project whose finished work waits with no live owner.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// waitingLog keeps the last delivery.waiting_work text per project, so a pass
// that finds no change logs nothing.
type waitingLog struct {
	mu   sync.Mutex
	last map[string]string
}

// line reports whether key's text is new or different from the last one, and
// records it.
func (w *waitingLog) line(key, text string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.last == nil {
		w.last = map[string]string{}
	}
	if was, ok := w.last[key]; ok && was == text {
		return false
	}
	w.last[key] = text
	return true
}

// keep forgets every key that is not in seen.
func (w *waitingLog) keep(seen map[string]bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for key := range w.last {
		if !seen[key] {
			delete(w.last, key)
		}
	}
}

// EscalateCallerSteps handles caller steps that waited past the stuck limit
// with no live session of the caller's agent. It wakes the agent once with the
// list of its waiting steps. When that cannot be done, or the agent has not
// come online when the wake window ends, the repo lead may act on them.
func (c *Coordinator) EscalateCallerSteps(ctx context.Context, stuckLimit time.Duration) {
	if stuckLimit <= 0 {
		return
	}
	now := c.store.now()
	tasks, err := c.store.UnownedCallerTasks(now.Add(-stuckLimit).Unix(), CallerLeadsFromContext(ctx)...)
	if err != nil {
		c.logLine("error", "where", "unowned caller steps", "err", err)
		return
	}
	var keys []string
	groups := map[string][]WaitingCallerTask{}
	for _, t := range tasks {
		if _, ok := groups[t.OwnerKey]; !ok {
			keys = append(keys, t.OwnerKey)
		}
		groups[t.OwnerKey] = append(groups[t.OwnerKey], t)
	}
	// An owner that is live again, or has nothing waiting, starts clean.
	if err := c.store.DropCallerEscalations(keys); err != nil {
		c.logLine("error", "where", "caller escalations cleanup", "err", err)
		return
	}
	for _, key := range keys {
		// A merger's step with no parent has nobody to wake or to offer to.
		if key == "" {
			continue
		}
		var value string
		var wokenAt int64
		err := c.store.db.QueryRow(`SELECT value,updated_at FROM gateway_state WHERE key=?`, CallerEscalationPrefix+key).Scan(&value, &wokenAt)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			c.wakeCallerAgent(ctx, key, groups[key])
		case err != nil:
			c.logLine("error", "where", "caller escalation read", "err", err)
		case value == "0" && now.Sub(time.Unix(0, wokenAt)) >= c.deps.WakeTimeout:
			if err := stateSet(c.store.db, CallerEscalationPrefix+key, "1", wokenAt); err != nil {
				c.logLine("error", "where", "caller escalation offer", "err", err)
			}
		}
	}
}

// wakeCallerAgent sends the list of waiting steps to the best offline session
// of the owner, which wakes it the way any message does. The attempt is
// recorded once. No session to wake, or no wake started, offers the steps to
// the repo lead at once.
func (c *Coordinator) wakeCallerAgent(ctx context.Context, key string, tasks []WaitingCallerTask) {
	now := c.store.now()
	// A session that is online but owns another step of the change (it is the
	// merger, say) may not act on these steps. The agent is still not offline,
	// so "no session of yours was online" would be false.
	var live bool
	if err := c.store.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions x WHERE (x.id=? OR x.agent_id=?) AND `+LiveSessionSQL+`)`, key, key).Scan(&live); err != nil {
		c.logLine("error", "where", "caller agent live check", "err", err)
		return
	}
	if live {
		// Nobody can be woken, and the live session may not act on the steps,
		// so the repo lead may act on them at once.
		if err := stateSet(c.store.db, CallerEscalationPrefix+key, "1", now.UnixNano()); err != nil {
			c.logLine("error", "where", "caller escalation write", "err", err)
		}
		return
	}
	var target string
	err := c.store.db.QueryRow(`SELECT s.id FROM sessions s JOIN delivery_changes c ON c.id=?
		WHERE s.online=0 AND s.worker='' AND s.harness IN ('claude','codex','opencode','agy') AND s.archived_at=0 AND s.replaced_by=''
		AND s.wake_failed_at=0
		AND (s.id=? OR (s.agent_id=? AND NOT `+OwnsOtherStepSQL("s")+`))
		ORDER BY CASE WHEN s.id=? THEN 0 ELSE 1 END,s.last_seen DESC,s.id LIMIT 1`,
		tasks[0].ChangeID, tasks[0].Caller, key, tasks[0].Caller).Scan(&target)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		c.logLine("error", "where", "caller agent wake target", "err", err)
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
		if _, err := c.store.db.Exec(`INSERT OR IGNORE INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
			VALUES(?,?,?,?,?,?,?,0,?,?,?,?)`, m.ID, m.ConversationID, m.ParentID, m.From, m.To, m.Type, m.Body,
			m.IdempotencyKey, m.CreatedAt.UnixNano(), m.ExpiresAt.UnixNano(), m.State); err != nil {
			c.logLine("error", "where", "caller agent wake message", "err", err)
			return
		}
		c.store.logMessage(m)
		if c.deps.Dispatch != nil {
			started = c.deps.Dispatch(ctx, m)
		}
		if !started && c.deps.WakeInFlight != nil {
			started = c.deps.WakeInFlight(target)
		}
	}
	offered := "0"
	if !started {
		offered = "1"
	}
	if err := stateSet(c.store.db, CallerEscalationPrefix+key, offered, now.UnixNano()); err != nil {
		c.logLine("error", "where", "caller escalation write", "err", err)
	}
}

// callerWakeBody lists the steps that wait for the owner, oldest first.
func callerWakeBody(tasks []WaitingCallerTask, now time.Time) string {
	const shown = 20
	var b strings.Builder
	fmt.Fprintf(&b, "[agent-net waiting steps]\n%d delivery steps wait for you and no session of yours was online. Claim and report each one:\n", len(tasks))
	for i, t := range tasks {
		if i == shown {
			fmt.Fprintf(&b, "- and %d more\n", len(tasks)-shown)
			break
		}
		title := protocol.NeutralizeMarkers(t.Title)
		if title == "" {
			title = t.ChangeID
		}
		fmt.Fprintf(&b, "- %s (%s): %s, waiting %s\n", title, t.ChangeID, t.Ref.String(), formatAge(now.Sub(time.Unix(t.CreatedAt, 0))))
	}
	return strings.TrimRight(b.String(), "\n")
}

// waitingWorkAfter is how long finished work may wait with no live owner
// before the gateway logs a line for its project.
const waitingWorkAfter = 24 * time.Hour

// SyncWaitingWorkAsks logs one line per project for finished changes that wait
// with no live owner. The log line is written when a project's text starts or
// changes, not on every read that still finds the same wait.
func (c *Coordinator) SyncWaitingWorkAsks(snapshot ...string) {
	s := c.store
	now := s.now()
	tasks, err := s.UnownedCallerTasks(now.Add(-waitingWorkAfter).Unix(), snapshot...)
	if err != nil {
		c.logLine("error", "where", "waiting work", "err", err)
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
		p := byProject[t.Project]
		if p == nil {
			p = &project{changes: map[string]bool{}, steps: map[string]bool{}, oldest: t.CreatedAt}
			byProject[t.Project] = p
			names = append(names, t.Project)
		}
		// A step handed out with its partner shares the change; only the
		// first one, the one that is ready, names the wait.
		if !p.changes[t.ChangeID] {
			p.steps[t.Ref.String()] = true
		}
		p.changes[t.ChangeID] = true
		if t.CreatedAt < p.oldest {
			p.oldest = t.CreatedAt
		}
	}
	sort.Strings(names)
	seen := map[string]bool{}
	complete := true
	for _, name := range names {
		p := byProject[name]
		lead, err := s.RepoLeadLiveness(name)
		if err != nil {
			c.logLine("error", "where", "waiting work lead", "err", err)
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
		if c.waitingLog.line(name, text) {
			c.logLine("delivery.waiting_work", "project", name, "text", text)
		}
	}
	if complete {
		c.waitingLog.keep(seen)
	}
}

// waitingWorkAge writes an age in whole hours below two days, else in days.
func waitingWorkAge(d time.Duration) string {
	if d < 48*time.Hour {
		return fmt.Sprintf("%d hours", int(d/time.Hour))
	}
	return fmt.Sprintf("%d days", int(d/(24*time.Hour)))
}
