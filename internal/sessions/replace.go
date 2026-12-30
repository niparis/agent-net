package sessions

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	dbdelivery "github.com/niparis/agent-net/internal/db/delivery"
	dbmessages "github.com/niparis/agent-net/internal/db/messages"
	dborg "github.com/niparis/agent-net/internal/db/org"
	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	dbworkers "github.com/niparis/agent-net/internal/db/workers"
	"github.com/niparis/agent-net/internal/protocol"
)

// RebindResumedSession keeps a session's ID when a restart resumed the same
// conversation under a new native ID, as a Claude Code background copy can.
// The record stays; only the harness handle moves. Only the machine that holds
// the session may ask, and not while it is working: a stopped session can
// still be reported online with an ended status until its harness drops it.
func (s *Store) RebindResumedSession(nodeID, sessionID, nativeID string) (bool, error) {
	if !ValidSessionID(sessionID) || strings.TrimSpace(nativeID) == "" {
		return false, reject("a resumed session needs its ID and the new native ID")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	q := dbsessions.On(tx)
	state, err := q.ResumeState(stmtCtx, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, reject("unknown session %s", sessionID)
	}
	if err != nil {
		return false, err
	}
	harness, current, replaced, status, online := state.Harness, state.NativeID, state.ReplacedBy, state.Status, state.Online
	if state.NodeID != nodeID {
		return false, reject("only the machine that holds a session can resume it")
	}
	if replaced != "" {
		return false, reject("session %s was replaced by %s", sessionID, replaced)
	}
	// A stopped session can still be reported as online with an ended status
	// until its harness drops it. A working session is not a restart.
	if online != 0 && status == "busy" {
		return false, reject("session %s is still working", sessionID)
	}
	if harness != "claude" && harness != "codex" && harness != "opencode" {
		return false, reject("%s cannot resume a conversation under a new native ID", harness)
	}
	if current == nativeID {
		return false, nil
	}
	used, err := q.CountSessionsByNative(stmtCtx, dbsessions.CountSessionsByNativeParams{NodeID: nodeID, Harness: harness, NativeID: nativeID})
	if err != nil {
		return false, err
	}
	if used > 0 {
		return false, reject("the resumed conversation %s is already a session", nativeID)
	}
	res, err := q.RebindNative(stmtCtx, dbsessions.RebindNativeParams{NewNative: nativeID, ID: sessionID, NodeID: nodeID, OldNative: current})
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n != 1 {
		return false, reject("session %s changed before the resume could keep its ID", sessionID)
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// ReplaceSession moves a restarted session's work to the session its new
// conversation registered, in one transaction, and marks the old record
// replaced. It is the fallback for a harness that cannot keep the session ID:
// a new conversation is a new session, but it is still the same caller.
//
// It moves the caller role of running and queued workers, the caller ownership
// of open and merged delivery changes and their steps, undelivered messages and open
// requests, the agent and repo binding, the lead role, and the name. The old
// record is marked replaced with its name cleared, so only the new session
// carries the name and the lead role.
// The new record takes the old name only when no other live session holds it.
// Both sessions are on nodeID: a daemon reports the restarts of its own machine.
func (s *Store) ReplaceSession(nodeID, sessionID, newSessionID string) (bool, error) {
	moved, _, err := s.replaceSession(nodeID, sessionID, newSessionID, replaceMove{})
	return moved, err
}

// ReplaceSessionForRestart is replaceSession with allowBusy, for the owner's
// repair path.
func (s *Store) ReplaceSessionForRestart(nodeID, sessionID, newSessionID string, allowBusy bool) (moved bool, why string, err error) {
	return s.replaceSession(nodeID, sessionID, newSessionID, replaceMove{allowBusy: allowBusy})
}

// replaceMove says how far one replace reaches.
type replaceMove struct {
	// allowBusy moves the work of a session that still works, for the owner's
	// repair.
	allowBusy bool
	// anyMachine lets the replacing session run on another machine than the old
	// one. Only the owner and the CTO ask for it. A daemon reports the restarts
	// of its own machine and leaves it false.
	anyMachine bool
}

// replaceSession moves the work, or says in why what kept it from moving
// (I3: a replace never answers moved:false without a reason).
func (s *Store) replaceSession(nodeID, sessionID, newSessionID string, move replaceMove) (moved bool, why string, err error) {
	if !ValidSessionID(sessionID) || !ValidSessionID(newSessionID) || sessionID == newSessionID {
		return false, "", reject("a replaced session needs its ID and a different new session")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, "", err
	}
	defer tx.Rollback()
	q := dbsessions.On(tx)
	old, err := q.ReplacedState(stmtCtx, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", reject("unknown session %s", sessionID)
	}
	if err != nil {
		return false, "", err
	}
	name, replaced, status, online := old.Name, old.ReplacedBy, old.Status, old.Online
	oldAgent, oldRepo := old.AgentID, old.RepoID
	if old.NodeID != nodeID {
		return false, "", reject("only the machine that holds a session can replace it")
	}
	// The restart may be reported twice (a poll and a retry), and the owner may
	// run the repair again for a pair that an earlier version moved only in
	// part. The first move wins; a repeat only repairs change ownership that
	// was missed, without renaming or moving the inbox twice. A session that
	// still works is not the one a restart replaced.
	if replaced == newSessionID {
		// Finish a replace that an earlier move left in part. The replacer
		// takes the old session's Agent, Repo and lead place, so a session
		// recorded as the replacement of a lead does not stay in the member
		// Agent and leave the lead Agent with a replaced lead and its members
		// with no parent. A first move already did this; the writes here find
		// nothing to change then.
		newAgent, err := q.SessionAgentID(stmtCtx, newSessionID)
		if errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Sprintf("session %s was already replaced by %s; nothing was left to move", sessionID, newSessionID), nil
		}
		if err != nil {
			return false, "", err
		}
		repaired, err := s.moveSessionBindingsTx(tx, sessionID, newSessionID, oldAgent, oldRepo)
		if err != nil {
			return false, "", err
		}
		// Repair ownership missed by an earlier version without moving names
		// or inbox entries again. The move is reported when it repairs a row,
		// so the owner's retry is not mistaken for a no-op. A session that
		// already holds both a stale and a current association keeps the
		// current one.
		owned, err := moveDeliveryOwnershipTx(tx, sessionID, newSessionID, s.now().UnixNano())
		if err != nil {
			return false, "", err
		}
		repaired += owned
		// Both Agents keep I1: the one the replacer now holds, and the one it
		// left. They are no-ops when the first move already placed it.
		if repaired > 0 {
			if err := s.keepLeadOfSessionTx(tx, newSessionID); err != nil {
				return false, "", err
			}
			if err := s.keepLeadTx(tx, newAgent); err != nil {
				return false, "", err
			}
		}
		if err := tx.Commit(); err != nil {
			return false, "", err
		}
		if repaired == 0 {
			return false, fmt.Sprintf("session %s was already replaced by %s; nothing was left to move", sessionID, newSessionID), nil
		}
		return true, "", nil
	}
	if replaced != "" {
		return false, fmt.Sprintf("session %s was already replaced by %s", sessionID, replaced), nil
	}
	if !move.allowBusy && online != 0 && status == "busy" {
		return false, fmt.Sprintf("session %s is still working", sessionID), nil
	}
	replacer, err := q.ReplacerState(stmtCtx, newSessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", reject("unknown session %s", newSessionID)
	}
	if err != nil {
		return false, "", err
	}
	newName, newAgentBefore := replacer.Name, replacer.AgentID
	if !move.anyMachine && replacer.NodeID != nodeID {
		return false, "", reject("the replacing session is on another machine")
	}
	if replacer.Worker != "" {
		return false, "", reject("a worker does not take over a restarted session")
	}
	// A replace back names the live session: one an earlier, wrong replace
	// marked replaced is live again, so its next report brings it online and
	// it can take the lead seat below. Left marked, both records would point
	// at each other and the project would have no lead.
	if err := q.UnmarkReplaced(stmtCtx, newSessionID); err != nil {
		return false, "", err
	}
	// The conversation takes the old name only when no other live session shows
	// it. Two live sessions must not share a name, or the holder's next report
	// renumbers it and the two swap names (decision 0024).
	oldName := name
	name = replacedSessionName(oldName, newName)
	if name != newName {
		held, err := dbsessions.NameHeld(tx, name, sessionID, newSessionID)
		if err != nil {
			return false, "", err
		}
		if held {
			name = newName
		}
	}
	now := s.now().UnixNano()

	// The lasting binding moves before worker_starts so queued starts inherit
	// the new session's updated agent_id.
	if _, err := s.moveSessionBindingsTx(tx, sessionID, newSessionID, oldAgent, oldRepo); err != nil {
		return false, "", err
	}
	// A merger place follows the conversation, unless the new record is
	// already the merger of another project.
	if err := dborg.New(tx).MoveRepoMerger(stmtCtx, dborg.MoveRepoMergerParams{NewSession: newSessionID, OldSession: sessionID}); err != nil {
		return false, "", err
	}
	// The caller role of running and queued workers and the ratings that were
	// waiting for this caller.
	if err := q.MoveWorkerCaller(stmtCtx, dbsessions.MoveWorkerCallerParams{NewOwner: newSessionID, OldOwner: sessionID}); err != nil {
		return false, "", err
	}
	if err := q.MoveQueuedWorkerCaller(stmtCtx, dbsessions.MoveQueuedWorkerCallerParams{NewOwner: newSessionID, OldOwner: sessionID}); err != nil {
		return false, "", err
	}
	if err := q.MoveWorkerStarts(stmtCtx, dbsessions.MoveWorkerStartsParams{NewOwner: newSessionID, OldOwner: sessionID}); err != nil {
		return false, "", err
	}
	if err := dbworkers.New(tx).MoveWorkerRunCaller(stmtCtx, dbworkers.MoveWorkerRunCallerParams{NewSession: newSessionID, OldSession: sessionID}); err != nil {
		return false, "", err
	}
	// Delivery ownership moves before the inbox, so an old duplicate step
	// notice is expired here and not handed to the new session as well.
	if _, err := moveDeliveryOwnershipTx(tx, sessionID, newSessionID, now); err != nil {
		return false, "", err
	}
	// The inbox: anything the session has not been given yet follows the new
	// record.
	if err := dbmessages.New(tx).MoveUndeliveredRecipient(stmtCtx, dbmessages.MoveUndeliveredRecipientParams{NewRecipient: newSessionID, OldRecipient: sessionID}); err != nil {
		return false, "", err
	}
	// The name belongs to the conversation, so both records carry it: the live
	// one shows it, and the replaced one says it was replaced by it.
	if err := dbsessions.CopyProfile(tx, sessionID, newSessionID, now); err != nil {
		return false, "", err
	}
	if err := q.TakeName(stmtCtx, dbsessions.TakeNameParams{Name: name, OldName: oldName, OldID: sessionID, NewID: newSessionID}); err != nil {
		return false, "", err
	}
	if err := q.MarkReplaced(stmtCtx, dbsessions.MarkReplacedParams{ReplacedBy: newSessionID, ID: sessionID}); err != nil {
		return false, "", err
	}
	// The lead moved with the conversation above; the Agent the new session
	// held before keeps I1 too.
	if err := s.keepLeadOfSessionTx(tx, newSessionID); err != nil {
		return false, "", err
	}
	if err := s.keepLeadTx(tx, newAgentBefore); err != nil {
		return false, "", err
	}
	if err := tx.Commit(); err != nil {
		return false, "", err
	}
	return true, "", nil
}

// moveSessionBindingsTx gives the replacer the old session's Agent, Repo and
// lead place, and reports how many rows it changed. oldAgent and oldRepo are
// the old session's own. One new conversation can take over several old ones
// (the lead and a member /new left behind), moved in no fixed order, so the
// Agent of a member never replaces the lead Agent a session already holds the
// seat of. An old session with no Agent or no Repo leaves the new one's.
func (s *Store) moveSessionBindingsTx(tx *sql.Tx, oldID, newID, oldAgent, oldRepo string) (int64, error) {
	keep, err := s.keepsLeadAgentQ(tx, oldAgent, newID)
	if err != nil {
		return 0, err
	}
	var changed int64
	q := dbsessions.On(tx)
	if oldAgent != "" && !keep {
		n, err := rowsChanged(q.TakeAgent(stmtCtx, dbsessions.TakeAgentParams{Agent: sql.NullString{String: oldAgent, Valid: true}, ID: newID}))
		if err != nil {
			return 0, err
		}
		changed += n
	}
	if oldRepo != "" {
		n, err := rowsChanged(q.TakeRepo(stmtCtx, dbsessions.TakeRepoParams{Repo: sql.NullString{String: oldRepo, Valid: true}, ID: newID}))
		if err != nil {
			return 0, err
		}
		changed += n
	}
	n, err := dborg.New(tx).MoveAgentLeads(stmtCtx, dborg.MoveAgentLeadsParams{NewSession: sql.NullString{String: newID, Valid: true}, OldSession: sql.NullString{String: oldID, Valid: true}})
	return changed + n, err
}

// moveDeliveryOwnershipTx moves the step notices, the open changes and the
// claimed steps of a caller, and reports how many rows it changed. A change
// still has work only while it is open or merged; done and stopped changes
// keep their history under the old caller.
func moveDeliveryOwnershipTx(tx *sql.Tx, oldID, newID string, now int64) (int64, error) {
	notices, err := dbdelivery.MoveStepNotices(tx, oldID, newID)
	if err != nil {
		return 0, err
	}
	changes, err := dbdelivery.New(tx).MoveChangeCaller(stmtCtx, dbdelivery.MoveChangeCallerParams{NewCaller: newID, Now: now, OldCaller: oldID})
	if err != nil {
		return 0, err
	}
	steps, err := dbdelivery.New(tx).MoveStepClaims(stmtCtx, dbdelivery.MoveStepClaimsParams{NewSession: newID, OldSession: oldID})
	if err != nil {
		return 0, err
	}
	return notices + changes + steps, nil
}

// rowsChanged is the number of rows a statement changed.
func rowsChanged(res sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ReplaceSessionForOwner is the owner's repair for a restart that already
// orphaned a session. It uses the same move as the automatic restart path. The
// owner or the CTO may ask from any machine, and the new session may run on
// another machine than the old one, because the work follows the conversation.
// It logs who moved the work and where.
func (s *Store) ReplaceSessionForOwner(oldSessionID, newSessionID, actor string) (protocol.SessionReplaceResult, error) {
	res := protocol.SessionReplaceResult{OldSession: oldSessionID, NewSession: newSessionID}
	old, ok, err := s.agent(oldSessionID)
	if err != nil {
		return res, err
	}
	if !ok {
		return res, reject("unknown session %s", oldSessionID)
	}
	moved, why, err := s.replaceSession(old.NodeID, oldSessionID, newSessionID, replaceMove{allowBusy: true, anyMachine: true})
	if err != nil {
		return res, err
	}
	res.Moved, res.Reason, res.OldName = moved, why, old.Profile.Name
	if !moved {
		return res, nil
	}
	if fresh, ok, err := s.agent(newSessionID); err == nil && ok {
		res.NewName = fresh.Profile.Name
	}
	source := "owner"
	if actor == "cto" {
		source = "cto"
	}
	s.logf("session.replaced", "source", source, "old", oldSessionID, "old_name", res.OldName, "new", newSessionID, "new_name", res.NewName)
	return res, nil
}

// replacedSessionName picks the name a restarted conversation keeps. An
// automatic name with the lower number wins, so a record renamed to
// "<name> 3" while the live one took "<name> 2" keeps the name the
// conversation had. A name the owner chose beats an automatic one.
func replacedSessionName(old, fresh string) string {
	if old == "" || old == fresh {
		return fresh
	}
	if fresh == "" {
		return old
	}
	oldBase, oldN := automaticNameParts(old)
	newBase, newN := automaticNameParts(fresh)
	if oldBase != newBase {
		return old
	}
	if oldN <= newN {
		return old
	}
	return fresh
}

// automaticNameParts splits "shop" and "shop 3" into the base and the number.
// The number of a name without one is 0, so it sorts before "shop 2".
func automaticNameParts(name string) (base string, n int) {
	if i := strings.LastIndexByte(name, ' '); i > 0 {
		if v, err := strconv.Atoi(name[i+1:]); err == nil && v >= 2 && strconv.Itoa(v) == name[i+1:] {
			return name[:i], v
		}
	}
	return name, 0
}

// keepsLeadAgentQ says whether a replacer keeps its own Agent and does not
// take the one of the session it replaces: it holds the lead seat of an Agent,
// and the old session's Agent leads nothing, so taking that Agent would turn
// the lead into a member and leave the Repo without a live lead.
func (s *Store) keepsLeadAgentQ(q AskDB, oldAgent, newSession string) (bool, error) {
	if oldAgent == "" {
		return false, nil
	}
	leads, err := s.agentLeadsAnythingQ(q, oldAgent)
	if err != nil || leads {
		return false, err
	}
	return dborg.LeadSeatHeld(q, newSession)
}
