package sessions

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	"github.com/niparis/agent-net/internal/protocol"
)

// SessionAgentStartTimeout bounds a lost launcher response: it must not hold
// new sessions or later selected starts indefinitely. Two minutes bounds
// recovery without making availability a setting.
const SessionAgentStartTimeout = 2 * time.Minute

// agentStart is the owner's Agent choice for a session being started. A
// pending start (native "") holds every new lasting session of its harness on
// the machine, except the existing ones, until its native ID is known. A
// failed start keeps its reason.
type agentStart struct {
	node, harness, native, agent, ref, cwd, owner, project string
	existing                                               []string
	expires                                                time.Time
	item, reason                                           string
}

// ReserveSessionAgent validates a choice, prepares a launch hold when Ref is
// present, or binds its exact native ID after the harness creates it. The
// daemon admits this call only through its owner or CTO path.
func (s *Store) ReserveSessionAgent(node string, p protocol.SessionAgentReservation) error {
	if _, err := s.ExpireSessionAgentStarts(); err != nil {
		return err
	}
	if err := s.requireMachineOwner(node, p.Owner, "session Agent selection requires the owner of this machine"); err != nil {
		return err
	}
	if p.Harness != "claude" && p.Harness != "pi" && p.Harness != "opencode" && p.Harness != "codex" && p.Harness != "agy" {
		return reject("Agent selection requires a harness with a known native session ID")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if p.Failed {
		if p.Ref == "" {
			return reject("failed start needs its reference")
		}
		if a := s.holds.take(func(a *agentStart) bool { return a.node == node && a.ref == p.Ref }); a != nil {
			if p.NativeID != "" {
				a.native = p.NativeID
			}
			err = s.failAgentStart(tx, a, "The daemon reported that the start failed")
		} else {
			err = s.noteLateAgentNative(tx, node, p)
		}
		if err != nil {
			return err
		}
		return tx.Commit()
	}
	s.holds.mu.Lock()
	failed := s.holds.failed[[2]string{node, p.Ref}] != nil && p.Ref != ""
	s.holds.mu.Unlock()
	if failed {
		if err = s.noteLateAgentNative(tx, node, p); err == nil {
			err = tx.Commit()
		}
		if err != nil {
			return err
		}
		return reject("Agent choice for %s failed; session uses the Repo-owner default", p.Ref)
	}
	state, err := dbsessions.On(tx).AgentStartState(stmtCtx, dbsessions.AgentStartStateParams{Agent: p.AgentID, NodeID: node, Harness: p.Harness, NativeID: p.NativeID})
	if err != nil {
		return err
	}
	role := state.Role
	if !state.Allowed {
		return reject("unknown or tombstoned Agent %q", p.AgentID)
	}
	// I5 (decision 0193): the one start refused is one that breaks the tree.
	// The CTO Agent has one session, the CTO, and a bot Agent belongs to its
	// connected app, so a started session cannot hold either.
	if role == "cto" || role == "bot" {
		return reject("refused by rule I1 of decision 0193: a started session cannot hold the %s Agent %q", role, p.AgentID)
	}
	a := &agentStart{node: node, harness: p.Harness, native: p.NativeID, agent: p.AgentID, ref: p.Ref, cwd: p.Cwd, owner: p.Owner, project: p.Project,
		expires: s.now().Add(SessionAgentStartTimeout)}
	switch {
	case p.Ref != "" && p.NativeID != "":
		return s.bindStartedAgent(tx, node, p)
	case p.Ref != "" && p.Cwd == "":
		return reject("pending start needs cwd")
	case p.Ref != "":
		_ = json.Unmarshal([]byte(state.Existing), &a.existing)
	case p.NativeID == "":
		return nil
	case state.Registered:
		return reject("session is already registered; its Agent cannot be selected at start")
	default:
		a.ref = p.NativeID
	}
	if !s.holds.add(a) {
		return reject("another %s start is already pending on this machine", p.Harness)
	}
	return nil
}

func (h *startHolds) add(a *agentStart) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := [3]string{a.node, a.harness, a.native}
	if h.agents[key] != nil {
		return false
	}
	if h.agents == nil {
		h.agents = map[[3]string]*agentStart{}
	}
	h.agents[key] = a
	return true
}

// take removes and returns a start that matches.
func (h *startHolds) take(match func(*agentStart) bool) *agentStart {
	h.mu.Lock()
	defer h.mu.Unlock()
	for k, a := range h.agents {
		if match(a) {
			delete(h.agents, k)
			return a
		}
	}
	return nil
}

// HeldSQL is the condition on sessions alias that a pending start holds the
// session: a new lasting session of its harness on its machine, not one that
// existed before the launch, and not one whose native ID a failed start
// named. Cwd is not used to guess which concurrent session the launch made.
func (s *Store) HeldSQL(alias string) (string, []any) {
	return s.heldSQL(alias)
}

func (s *Store) heldSQL(alias string) (string, []any) {
	h := &s.holds
	h.mu.Lock()
	defer h.mu.Unlock()
	var holds []dbsessions.Hold
	for _, a := range h.agents {
		if a.native != "" {
			continue
		}
		failed := []string{}
		for _, f := range h.failed {
			if f.node == a.node && f.harness == a.harness && f.native != "" {
				failed = append(failed, f.native)
			}
		}
		holds = append(holds, dbsessions.Hold{Node: a.node, Harness: a.harness, Existing: a.existing, Failed: failed})
	}
	return dbsessions.HeldWhere(alias, holds)
}

// ApplyStartedAgent gives a new session the Agent its launch reserved.
func (s *Store) ApplyStartedAgent(q AskDB, node string, in protocol.SessionInfo, id string, known bool) error {
	return s.applyStartedAgent(q, node, in, id, known)
}

func (s *Store) applyStartedAgent(q AskDB, node string, in protocol.SessionInfo, id string, known bool) error {
	a := s.holds.take(func(a *agentStart) bool {
		return a.node == node && a.harness == in.Harness && a.native == in.NativeID && in.NativeID != ""
	})
	if a == nil {
		// A pending launch must not temporarily impersonate the Repo's default Agent.
		held, args := s.heldSQL("sessions")
		return dbsessions.ClearHeldAgent(q, id, held, args)
	}
	var active bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM agents WHERE id=? AND tombstone=0)`, a.agent).Scan(&active)
	switch {
	case err != nil:
	case known || in.Worker != nil:
		err = reject("Agent start reservation cannot replace a registered or worker identity")
	case !active:
		err = reject("selected Agent was tombstoned before registration")
	default:
		return dbsessions.On(q).SetStartedAgent(stmtCtx, startedAgent(a.agent, id))
	}
	s.holds.add(a)
	return err
}

// SessionAgentPending says whether a session still waits for its selected
// Agent to bind.
func (s *Store) SessionAgentPending(id string) (bool, error) {
	if _, err := s.ExpireSessionAgentStarts(); err != nil {
		return false, err
	}
	held, args := s.heldSQL("s")
	return dbsessions.IsHeld(s.db, id, held, args)
}

func (s *Store) bindStartedAgent(tx *sql.Tx, node string, p protocol.SessionAgentReservation) error {
	pending := s.holds.take(func(a *agentStart) bool {
		return a.node == node && a.harness == p.Harness && a.native == "" && a.ref == p.Ref && a.agent == p.AgentID
	})
	if pending == nil {
		return reject("unknown pending Agent start")
	}
	q := dbsessions.On(tx)
	started, err := q.StartedSession(stmtCtx, dbsessions.StartedSessionParams{NodeID: node, Harness: p.Harness, NativeID: p.NativeID})
	id, actualCwd, worker := started.ID, started.Cwd, started.Worker
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if id == "" {
		bound := *pending
		bound.native, bound.owner, bound.project = p.NativeID, p.Owner, p.Project
		s.holds.add(&bound)
	} else if slices.Contains(pending.existing, id) || worker != "" || actualCwd != pending.cwd {
		s.holds.add(pending)
		return reject("start must bind its newly created session")
	} else if err = q.SetStartedAgent(stmtCtx, startedAgent(p.AgentID, id)); err != nil {
		return err
	} else if err = s.keepLeadTx(tx, p.AgentID); err != nil {
		return err
	}
	// Release unrelated new sessions to their ordinary default agent. The
	// selected session already has its explicit Agent, or a native reservation.
	if err = s.assignDefaultSessionAgentsQ(tx, dbsessions.WhereMachineHarness, node, p.Harness); err != nil {
		return err
	}
	return tx.Commit()
}

// startedAgent marks a session as the one agent-net started for the Agent.
func startedAgent(agent, session string) dbsessions.SetStartedAgentParams {
	return dbsessions.SetStartedAgentParams{AgentID: sql.NullString{String: agent, Valid: true}, StartedBy: protocol.StartedByAgentNet, ID: session}
}

// ExpireSessionAgentStarts ends the Agent choices that waited too long.
func (s *Store) ExpireSessionAgentStarts() ([]string, error) {
	now := s.now()
	expired := func(a *agentStart) bool { return !now.Before(a.expires) }
	var starts []*agentStart
	for a := s.holds.take(expired); a != nil; a = s.holds.take(expired) {
		starts = append(starts, a)
	}
	if len(starts) == 0 {
		return nil, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var nodes []string
	for _, a := range starts {
		if err = s.failAgentStart(tx, a, "Agent choice expired after two minutes"); err != nil {
			return nil, err
		}
		nodes = append(nodes, a.node)
	}
	return nodes, tx.Commit()
}

// failAgentStart records a start already out of the holds: the sessions it
// held get their Repo-owner default, and the log keeps the reason.
func (s *Store) failAgentStart(tx *sql.Tx, a *agentStart, reason string) error {
	held, args := s.heldSQL("sessions")
	if err := s.assignDefaultSessionAgentsQ(tx, dbsessions.WhereMachineHarness+` AND NOT `+held, append([]any{a.node, a.harness}, args...)...); err != nil {
		return err
	}
	var id string
	if a.native != "" {
		id, _ = dbsessions.On(tx).SessionIDByNative(stmtCtx, dbsessions.SessionIDByNativeParams{NodeID: a.node, Harness: a.harness, NativeID: a.native})
	}
	s.logf("session.agent_choice_failed", "ref", a.ref, "project", a.project, "text", s.agentChoiceFailureText(tx, a.ref, a.harness, a.project, id), "reason", reason)
	a.reason = reason
	s.holds.mu.Lock()
	defer s.holds.mu.Unlock()
	if s.holds.failed == nil {
		s.holds.failed = map[[2]string]*agentStart{}
	}
	s.holds.failed[[2]string{a.node, a.ref}] = a
	return nil
}

// When the native ID was lost, name the new harness session without guessing
// which concurrent session was selected. A later exact ID updates this same item.
func (s *Store) agentChoiceFailureText(q Queryer, ref, harness, project, id string) string {
	label := "new " + harness + " session"
	agent := "Repo-owner Agent"
	if id != "" {
		if r, err := dbsessions.On(q).AttachedAgent(stmtCtx, id); err == nil {
			label, project = r.Name, r.RepoID
			if r.DisplayName != "" {
				return fmt.Sprintf("Agent choice for %s failed; %s uses the default %s", ref, label, r.DisplayName)
			}
		}
	}
	var name string
	if err := q.QueryRow(`SELECT COALESCE(a.display_name,r.lead_agent_id,'unassigned Agent') FROM repos r LEFT JOIN agents a ON a.id=r.lead_agent_id WHERE r.id=?`, project).Scan(&name); err == nil && name != "" {
		agent = name
	}
	return fmt.Sprintf("Agent choice for %s failed; %s uses the default %s", ref, label, agent)
}

func (s *Store) noteLateAgentNative(tx *sql.Tx, node string, p protocol.SessionAgentReservation) error {
	if p.NativeID == "" {
		return nil
	}
	s.holds.mu.Lock()
	if f := s.holds.failed[[2]string{node, p.Ref}]; f != nil && f.native == "" {
		f.native = p.NativeID
	}
	s.holds.mu.Unlock()
	id, err := dbsessions.On(tx).SessionIDByNative(stmtCtx, dbsessions.SessionIDByNativeParams{NodeID: node, Harness: p.Harness, NativeID: p.NativeID})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	held, args := s.heldSQL("sessions")
	if err == nil {
		err = s.assignDefaultSessionAgentsQ(tx, dbsessions.WhereSession+` AND NOT `+held, append([]any{id}, args...)...)
	}
	if err != nil {
		return err
	}
	return s.updateFailedAgentSession(tx, node, p.Harness, p.NativeID, id)
}

// UpdateFailedAgentSession is the hook a failed Agent choice may repair its
// session with. It has nothing to repair yet.
func (s *Store) UpdateFailedAgentSession(q AskDB, node, harness, native, id string) error {
	return s.updateFailedAgentSession(q, node, harness, native, id)
}

func (s *Store) updateFailedAgentSession(_ AskDB, _, _, _, _ string) error {
	return nil
}

// SessionAgentStartStatus answers how a start's Agent choice ended.
func (s *Store) SessionAgentStartStatus(node, owner, ref string) (protocol.StartedSession, error) {
	if _, err := s.ExpireSessionAgentStarts(); err != nil {
		return protocol.StartedSession{}, err
	}
	if err := s.requireMachineOwner(node, owner, "owner authority required"); err != nil {
		return protocol.StartedSession{}, err
	}
	r := protocol.StartedSession{ID: ref}
	s.holds.mu.Lock()
	defer s.holds.mu.Unlock()
	if f := s.holds.failed[[2]string{node, ref}]; f != nil {
		r.Status, r.Error = "failed", f.reason
	}
	return r, nil
}
