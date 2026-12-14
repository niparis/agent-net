package sessions

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/org"
	"github.com/niparis/agent-net/internal/protocol"
)

type wakeClaim struct{ token, node, native string }

// WakeClaim is a wake claim as a caller that built one before the coordinator
// existed passes it in, for SeedWakeClaims.
type WakeClaim struct{ Token, Node, Native string }

// WakeRebind is the machine's request to keep a resumed conversation's identity.
type WakeRebind struct {
	SessionID string `json:"session_id"`
	Token     string `json:"token"`
	NativeID  string `json:"native_id"`
}

const WakeBackoff = 10 * time.Minute
const WakeTimeout = 2 * time.Minute

// ClaimWake atomically limits attempts and extends pending messages past the
// bounded wake. It uses the same database transaction as expiry, so expiry
// cannot win after a wake has been claimed. A crash leaves a bounded extension.
func (s *Store) ClaimWake(session string) (bool, error) {
	now := s.now()
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE sessions SET wake_attempted_at=? WHERE id=? AND wake_attempted_at<=?`, now.UnixNano(), session, now.Add(-WakeBackoff).UnixNano())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	// Keep all already queued messages available while the daemon is starting,
	// and allow time for normal registration and dispatch after it answers.
	_, err = tx.Exec(`UPDATE messages SET expires_at=MAX(expires_at,?) WHERE recipient=?
 AND state IN ('stored','dispatched','failed') AND expires_at>?`, now.Add(WakeTimeout+time.Minute).UnixNano(), session, now.UnixNano())
	if err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// WakeHarness tells whether agent-net can resume an offline session of this
// harness at all. Pi cannot: its rpc mode does not open an existing session.
func WakeHarness(h string) bool { return protocol.WakeHarness(h) }

// StepWakeHarness tells whether delivery step work can wake an offline session
// of this harness. It adds Antigravity to WakeHarness: agy resumes only in a
// pane of agent-net's herdr, so a plain message does not ask for that, but a
// step must not wait for a lead that runs on it (decision 0208).
func StepWakeHarness(h string) bool { return WakeHarness(h) || h == "agy" }

// IsStepMessage tells whether the reserved sender's message is about delivery
// steps that wait for its recipient: a step task, a stuck notice or the list of
// waiting steps.
func IsStepMessage(m protocol.Message) bool {
	if m.From != "agent-net" {
		return false
	}
	for _, prefix := range []string{"step_", "delivery:stuck:", "delivery:agentwake:"} {
		if strings.HasPrefix(m.IdempotencyKey, prefix) {
			return true
		}
	}
	return false
}

// RoleSession tells whether a session holds a role other agents rely on: the
// merger of a project. It is woken whatever its agent's wake
// and autonomy settings say, because those settings are made for coding
// sessions (decision 0171). The CTO is not here: the daemon keeps it running
// and delivers to it directly. A lookup error is false.
func (s *Store) RoleSession(id string) bool {
	var held bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM repos WHERE merger_session=?)`, id).Scan(&held)
	return err == nil && held
}

// AutonomyWake tells whether the agent's autonomy rule lets agent-net wake it
// for a message. A lookup error is off.
func (c *Coordinator) AutonomyWake(a protocol.AgentView) bool {
	mode, err := c.agentAutonomy(a)
	return err == nil && mode == protocol.AutonomyWake
}

func (c *Coordinator) WakeOnMessage(a protocol.AgentView) bool {
	return c.agentWakeOnMessage(a)
}

// WakeReceiptNote adds to the sender's routing note when a message waits for an
// offline session that is not woken: a Pi session that autonomy would wake, or
// any wakeable session when wake is off, when it is being woken, or when its
// last wake failed. started says that dispatching m started a wake of the session.
func (c *Coordinator) WakeReceiptNote(m protocol.Message, route string, started bool) string {
	if m.State != protocol.StateStored {
		return route
	}
	a, ok, err := c.store.agent(m.To)
	if err != nil || !ok || a.Worker != nil || a.Online {
		return route
	}
	line := ""
	if moved, err := c.store.RedirectReceipt(m); err != nil {
		c.logLine("error", "where", "redirect receipt", "msg", m.ID, "err", err)
	} else {
		line = moved
	}
	switch {
	case line != "":
	case a.Harness == "pi" && c.AutonomyWake(a):
		line = "Pi sessions are not woken by messages"
	case WakeHarness(a.Harness):
		line = c.WakeStatusLine(a, started)
	}
	if line == "" {
		return route
	}
	if route == "" {
		return line
	}
	return route + " " + line
}

// WakeForMessage wakes an offline session for m when the wake rules allow it. It
// reports whether it started a wake of the session.
func (c *Coordinator) WakeForMessage(ctx context.Context, a protocol.AgentView, m protocol.Message) bool {
	harness := WakeHarness(a.Harness) || (StepWakeHarness(a.Harness) && IsStepMessage(m))
	if !harness || a.Worker != nil || a.Online || m.State != protocol.StateStored || !m.ExpiresAt.After(c.store.now()) {
		return false
	}
	if m.From == "agent-net" && len(m.IdempotencyKey) >= 5 && m.IdempotencyKey[:5] == "step_" {
		current, err := c.stepMessageCurrent(m.ID)
		if err != nil || !current {
			return false
		}
	} else if !c.WakeAllowed(a, IsLoopMessage(m) || c.AutonomyWake(a)) {
		// A queued message wakes only what WakeAllowed lets it wake. The step
		// messages below keep the rule of their ready task (WakeSession). A
		// standing loop tick counts as an autonomy wake (the owner set the loop).
		return false
	}
	fromMessage := c.WakeAllowed(a, IsLoopMessage(m) || c.AutonomyWake(a))
	return c.WakeSessionAs(ctx, a, IsLoopMessage(m), fromMessage)
}

// WaitingReason says why an offline recipient will not be woken for a queued
// message, so its sender is told at once and not at expiry. It is empty when a
// wake is under way or can still start (the machine is away, or a wake ran
// moments ago), because the message then waits for a reason the sender need
// not act on.
func (c *Coordinator) WaitingReason(a protocol.AgentView, m protocol.Message) string {
	if a.Online || m.State != protocol.StateStored || !m.ExpiresAt.After(c.store.now()) {
		return ""
	}
	if d, ok, err := readStoodDown(c.store.db, c.store.sessionRepoSQL(), a.SessionID); err == nil && ok && a.Worker == nil && d.Reason() != "" {
		return "it is offline and is not woken, because " + d.Reason() + ", and no other session could take the message. It is delivered when the session starts again"
	}
	switch {
	case a.Worker != nil:
		if c.isWorkerResuming(a.SessionID) {
			return ""
		}
		if queued, err := c.resumeIsQueued(a.SessionID); err == nil && queued {
			return ""
		}
		return "it is an ended worker, and a message does not start a worker. It is delivered only if the worker is started again"
	case a.Harness == "pi" && c.AutonomyWake(a):
		return "it is offline, and Pi sessions are not woken by messages. It is delivered when the session starts again"
	case !WakeHarness(a.Harness):
		return ""
	case !c.WakeAllowed(a, IsLoopMessage(m) || c.AutonomyWake(a)):
		return "it is offline, and wake is off for this agent. It is delivered when the session starts again"
	case c.WakeInFlight(a.SessionID):
		return ""
	}
	if reason, ok := c.store.WakeFailure(a.SessionID); ok {
		return "it is offline, and its last wake failed: " + strings.TrimSuffix(reason, ".") + ". It is delivered when the session starts again. The next message sent after " + strconv.Itoa(int(WakeBackoff.Minutes())) + " minutes asks for a wake again"
	}
	return ""
}

// TellWaiting gives the sender of m the early notice when WaitingReason has one.
func (c *Coordinator) TellWaiting(ctx context.Context, a protocol.AgentView, m protocol.Message) {
	reason := c.WaitingReason(a, m)
	if reason == "" {
		return
	}
	notice, ok, err := c.waitingNotice(m, reason)
	if err != nil {
		c.logLine("error", "where", "waiting notice", "msg", m.ID, "err", err)
		return
	}
	if ok {
		c.dispatch(ctx, notice)
	}
}

// OnlineWait is how long a wake that the machine accepted may take to bring the
// session online (decision 0099). A machine can accept a wake and start
// nothing, for instance when it holds the session live already, so the
// gateway checks the result instead of trusting the answer.
//
// A cold Claude or Codex start on a loaded machine can take more than 30
// seconds, so the wait is 2 minutes. A session that comes online later clears
// the failure this wait records (see upsertSession).
const OnlineWait = 2 * time.Minute

// AwaitOnline waits until the session is online, up to the gateway's online
// wait. It returns an error that says so when it is not. A read error is not a
// failed wake and returns nil.
func (c *Coordinator) AwaitOnline(ctx context.Context, session string) error {
	wait := c.wakeOnlineWait()
	if wait <= 0 {
		wait = OnlineWait
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		a, ok, err := c.store.agent(session)
		if err != nil || !ok || a.Online {
			return nil
		}
		select {
		case <-deadline.C:
			return fmt.Errorf("the machine accepted the wake, but the session did not come online within %s", wait.Round(time.Second))
		case <-ctx.Done():
			return nil
		case <-c.done:
			return nil
		case <-tick.C:
		}
	}
}

// IsLoopMessage tells whether the reserved sender's message is a standing
// loop tick. The owner set the loop, so it may wake a session the way an
// autonomy wake does.
func IsLoopMessage(m protocol.Message) bool {
	return m.From == "agent-net" && strings.HasPrefix(m.IdempotencyKey, "loop:")
}

// ResumeGone wakes a lasting session whose process ended without agent-net
// stopping it, while its lead is online: it should show as long as its lead
// does. WakeSession leaves out workers and stood-down sessions.
func (c *Coordinator) ResumeGone(ctx context.Context, node, session string) {
	lead, err := org.SessionLeadQ(c.store.db, session)
	if err != nil {
		c.logLine("error", "where", "resume gone session", "session", session, "err", err)
		return
	}
	l, ok, err := c.store.agent(lead)
	if err != nil || !ok || !l.Online {
		return
	}
	if a, ok, err := c.store.agent(session); err == nil && ok && a.NodeID == node {
		c.WakeSession(ctx, a)
	}
}

// WakeSession is shared by queued step messages and explicitly assigned ready
// step tasks. The Claude background wake does not depend on autonomy. Every
// other wake does: an interactive Claude session, Codex and OpenCode. The
// receiving daemon makes the final safety checks.
func (c *Coordinator) WakeSession(ctx context.Context, a protocol.AgentView) {
	c.WakeSessionAs(ctx, a, false, false)
}

// WakeSessionAs is WakeSession. loop says the wake is a standing loop tick,
// which does not need the autonomy rule. fromMessage says the wake was
// permitted by WakeForMessage (e.g. by wake_on_message). It reports whether it
// started a wake: the claim is taken and the call to the machine is under way.
func (c *Coordinator) WakeSessionAs(ctx context.Context, a protocol.AgentView, loop, fromMessage bool) bool {
	// A replaced session was stopped on purpose: its work and its messages
	// belong to the session that replaced it. An archived or stood-down
	// session is never woken either (see stood_down.go).
	if !StepWakeHarness(a.Harness) || a.Worker != nil || a.Online || a.ReplacedBy != "" || c.store.WakeBlocked(a.SessionID) {
		return false
	}
	// A role session is woken whatever the autonomy setting. The frame carries
	// the autonomy, which is what lets the machine wake a Codex or OpenCode one.
	autonomy := loop || c.AutonomyWake(a) || c.store.RoleSession(a.SessionID)
	if !fromMessage {
		if !autonomy && (a.Harness != "claude" || a.Mode == protocol.ModeForeground) {
			return false
		}
	}
	if online, _ := c.nodeOnline(a.NodeID); !online {
		return false
	}
	claimed, err := c.store.ClaimWake(a.SessionID)
	if err != nil {
		c.logLine("error", "where", "claim session wake", "session", a.SessionID, "err", err)
		return false
	}
	if !claimed {
		return false
	}
	token := protocol.NewID("wake")
	c.wakeMu.Lock()
	if c.wakeClaims == nil {
		c.wakeClaims = make(map[string]wakeClaim)
	}
	c.wakeClaims[a.SessionID] = wakeClaim{token: token, node: a.NodeID, native: a.NativeID}
	c.wakeMu.Unlock()
	// The wake outlives the caller. A message from a bot or an app arrives on an
	// HTTP request whose context ends when the handler returns, and the machine
	// may still be answering. The wake keeps the caller's values, and WakeTimeout
	// still bounds the call. Every caller of dispatch gets this, so none of them
	// needs its own copy.
	wctx := context.WithoutCancel(ctx)
	// The claim is removed when the machine has answered, on every path after
	// this point, and not later: a wake is over when the machine answers. The wait
	// for the session to come online (AwaitOnline) runs after the claim is gone,
	// so it is no wake in flight: a message that arrives meanwhile neither joins
	// it nor holds it. The claim is removed after the answer is recorded, so a
	// receipt written while the claim is set can only say that a wake is under way.
	go func() {
		var once sync.Once
		release := func() {
			once.Do(func() {
				c.wakeMu.Lock()
				if c.wakeClaims[a.SessionID].token == token {
					delete(c.wakeClaims, a.SessionID)
				}
				c.wakeMu.Unlock()
			})
		}
		defer release()
		cctx, cancel := context.WithTimeout(wctx, WakeTimeout)
		defer cancel()
		frame := map[string]string{"session_id": a.SessionID, "token": token}
		if autonomy || fromMessage {
			frame["autonomy"] = protocol.AutonomyWake
		}
		raw, err := c.callNode(cctx, a.NodeID, protocol.FrameSessionWake, frame)
		if err != nil {
			// An untrusted folder can stop the wake before it starts. The owner
			// gets the same one-click trust ask a start would give.
			if strings.Contains(strings.ToLower(err.Error()), "trust") && a.Cwd != "" {
				c.raiseTrustAsk(a.SessionID, a.NodeID, a.Hostname, a.Cwd, a.Profile.Project, a.SessionID, nil)
			}
			c.logLine("error", "where", "session wake", "session", a.SessionID, "err", err)
			c.WakeFailed(wctx, a.SessionID, token, err)
			return
		}
		release()
		var res protocol.StartedSession
		if json.Unmarshal(raw, &res) == nil && res.Status == "needs_trust" && res.Path != "" {
			c.raiseTrustAsk(a.SessionID, a.NodeID, a.Hostname, res.Path, res.Project, a.SessionID, nil)
		}
		if err := c.AwaitOnline(wctx, a.SessionID); err != nil {
			c.logLine("error", "where", "session wake", "session", a.SessionID, "err", err)
			c.WakeFailed(wctx, a.SessionID, token, err)
			return
		}
		if err := c.store.ClearWakeFailure(a.SessionID); err != nil {
			c.logLine("error", "where", "clear session wake failure", "session", a.SessionID, "err", err)
		}
	}()
	return true
}

// WakeInFlight tells whether a wake of the session is under way, started by any
// message: claimed, and not yet answered by the machine. A receipt uses it for a
// message that joins a wake another message started.
func (c *Coordinator) WakeInFlight(session string) bool {
	c.wakeMu.Lock()
	defer c.wakeMu.Unlock()
	_, ok := c.wakeClaims[session]
	return ok
}

// On reconnect, queued messages can have arrived while the machine was away.
// A session whose last wake the machine refused is not asked again here: only a
// new message asks (see WakeFailed).
func (c *Coordinator) WakePending(ctx context.Context, node string) {
	pending, err := c.store.PendingWakeMessages(node)
	if err != nil {
		c.logLine("error", "where", "wake pending", "err", err)
		return
	}
	// dispatch moves a message for a replaced session to its replacement first.
	for _, m := range pending {
		c.dispatch(ctx, m)
	}
}

// A resume can produce a copy with a different native ID. While the daemon
// still holds discovery's lock, preserve the gateway identity so queued work,
// merger ownership and trust stay with the resumed conversation. Only the
// machine and the specific in-flight wake can request the rebind.
func (c *Coordinator) RebindWake(node string, p WakeRebind) error {
	c.wakeMu.Lock()
	claim, ok := c.wakeClaims[p.SessionID]
	c.wakeMu.Unlock()
	if !ok || claim.node != node || claim.token != p.Token || p.NativeID == "" || p.NativeID == claim.native {
		return reject("unknown session wake")
	}
	res, err := c.store.db.Exec(`UPDATE sessions SET native_id=? WHERE id=? AND node_id=? AND native_id=?
 AND harness='claude' AND online=0 AND worker='' AND NOT EXISTS
 (SELECT 1 FROM sessions WHERE node_id=? AND harness='claude' AND native_id=?)`,
		p.NativeID, p.SessionID, node, claim.native, node, p.NativeID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return reject("session wake changed before rebind")
	}
	return nil
}

// PendingWakeMessages lists the stored messages that wait for an offline
// session on a node whose harness can be woken.
func (s *Store) PendingWakeMessages(node string) ([]protocol.Message, error) {
	return s.queryMessages(`JOIN sessions r ON r.id=m.recipient
 WHERE r.node_id=? AND r.online=0 AND r.harness IN ('claude','codex','opencode','agy') AND r.worker=''
 AND r.wake_failed_at=0
 AND m.state='stored' AND m.expires_at>? ORDER BY m.created_at,m.rowid`, node, s.now().UnixNano())
}
