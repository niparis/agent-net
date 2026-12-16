package workers

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	dbworkers "github.com/niparis/agent-net/internal/db/workers"
	"github.com/niparis/agent-net/internal/protocol"
)

// WorkerStart is a start of a worker that the gateway handed to a machine and
// tracks. The reference is the StartRef the gateway chose, which a queued start
// uses as its queue ID. A machine can only report what it was given: a report
// names one of its own tracked starts, and the owner, project and harness of
// the notice come from this record, never from the report.
//
// A start is open until one of these ends it, once:
//   - closed: the worker is running and its task was sent. The machine can no
//     longer say it never started.
//   - not_started: the machine said it never became a worker, or the gateway
//     ended it because the machine never reported it (ExpireStarts).
//   - refused: the brief check refused the start, so no machine ever held it. It
//     is closed when made, and counts the retries of one task (brief_check.go).
type WorkerStart struct {
	Ref, NodeID, Owner, Project, Harness, Permissions, State string
}

// closedStartKeep is how long a closed start stays, counted from the day it
// closed. An open start is not pruned: it may still be reported, and ExpireStarts
// ends it when it can no longer be. A start that holds the owner's choice stays
// as long as its worker session.
const closedStartKeep = 30 * 24 * time.Hour

// startLimit is how long an open start may wait for its machine to report it
// while no live worker holds it. A launch gives up after the machine's background
// start timeout, 10 minutes by default. The limit is well above that, so the
// gateway does not end a launch that the machine is still allowed to make.
const startLimit = time.Hour

// Why the gateway ends a start that its machine never reported. The owner reads
// these in agent_workers_find.
const (
	reasonWorkerEnded    = "the worker ended, and its machine never confirmed the start"
	reasonNeverConfirmed = "the machine never confirmed the start"
)

// TrackWorkerStart records a start that the gateway handed to a machine.
func (s *Store) TrackWorkerStart(ref, nodeID, owner, project, harness, permissions string) error {
	return s.TrackWorkerStartDone(ref, nodeID, owner, project, harness, permissions)
}

// trackWorkerStart records a start that the gateway handed to a machine. done
// is the brief's done list, kept so the change the worker delivers can carry
// it (decision 0146).
func (s *Store) TrackWorkerStartDone(ref, nodeID, owner, project, harness, permissions string, done ...[]string) error {
	if ref == "" || nodeID == "" || owner == "" {
		return nil
	}
	if err := dbworkers.PruneClosedStarts(s.db, s.now().Add(-closedStartKeep).UnixNano()); err != nil {
		return err
	}
	list := "[]"
	if len(done) > 0 && len(done[0]) > 0 {
		raw, err := json.Marshal(done[0])
		if err != nil {
			return err
		}
		list = string(raw)
	}
	return dbworkers.InsertWorkerStart(s.db, dbworkers.WorkerStartInsert{Ref: ref, NodeID: nodeID, Owner: owner,
		Project: project, Harness: harness, Permissions: permissions, CreatedAt: s.now().UnixNano(), Done: list})
}

// SetStartTitle names a tracked start, so a failure can be listed by it.
func (s *Store) SetStartTitle(ref, title string) error {
	return dbworkers.SetStartTitle(s.db, ref, title)
}

// RecordFailedStart keeps a start that will never be a worker, with why, so
// agent_workers_find can show it. It lasts as long as a closed start.
func (s *Store) RecordFailedStart(nodeID, ref, owner, project, harness, title, reason string) error {
	now := s.now().UnixNano()
	return dbworkers.RecordFailedStart(s.db, dbworkers.RecordFailedStartParams{Ref: ref, NodeID: nodeID, Owner: owner,
		Project: project, Harness: harness, Title: title, Reason: notStartedReasonText(reason), At: now})
}

// startDoneForSession reads the done list of the start that became a worker
// session. An older start, or one from a caller that did not use the
// structured brief, has none.
func (s *Store) StartDoneForSession(sessionID string) []string {
	if sessionID == "" {
		return nil
	}
	raw, err := dbworkers.StartDone(s.db, sessionID)
	if err != nil {
		return nil
	}
	var done []string
	if err := json.Unmarshal([]byte(raw), &done); err != nil {
		return nil
	}
	return done
}

// startSession records the session a start became, when the machine's launch
// answer names it.
func (s *Store) StartSession(nodeID, ref, sessionID string) error {
	if ref == "" || sessionID == "" {
		return nil
	}
	return dbworkers.BindStartSession(s.db, sessionID, ref, nodeID)
}

// markStartUnknown marks an open start as unknown when its launch call timed out
// or disconnected. It stays open until a started or not-started report arrives.
func (s *Store) MarkStartUnknown(nodeID, ref string) error {
	if ref == "" {
		return nil
	}
	return dbworkers.MarkStartUnknown(s.db, ref, nodeID)
}

// verifyStart refuses a reference that belongs to another machine, another
// owner or another worker than the one the call names. A reference from an
// older daemon (before start tracking) falls back to untracked if not found.
// A node whose daemon tracks starts must provide a valid tracked reference.
// A node whose daemon tracks session binding (>= 0.4.131) must provide a reference
// that is bound to this worker session. A start whose state is not open is refused,
// except one that another call is relaying: that answer asks for a retry. If the
// start is already closed with the same session, it returns alreadyClosed=true.
func (s *Store) VerifyStart(nodeID, ref, owner, sessionID string) (bool, error) {
	if ref == "" {
		return false, reject("start reference required")
	}
	var rn, ro, rs, rstate string
	st, err := dbworkers.StartState(s.db, ref)
	if errors.Is(err, sql.ErrNoRows) {
		return false, reject("start %s is not tracked", ref)
	}
	if err != nil {
		return false, err
	}
	rn, ro, rs, rstate = st.NodeID, st.Owner, st.SessionID, st.State
	if rn != nodeID || ro != owner {
		return false, reject("start %s does not belong to that machine, owner and worker", ref)
	}
	if rstate == "closed" {
		if rs == sessionID {
			return true, nil
		}
		return false, reject("start %s does not belong to that machine, owner and worker", ref)
	}
	if rstate == "starting" {
		// Another call for this start is relaying its task right now. Ask the
		// caller to try again: that call closes the start, and the retry then
		// succeeds without a second task.
		return false, protocol.RetryableError{Err: reject("start %s is not open yet", ref)}
	}
	if rstate != "open" {
		return false, reject("start %s is not open", ref)
	}
	if rs != sessionID {
		return false, reject("start %s does not belong to that machine, owner and worker", ref)
	}
	return false, nil
}

// verifyStartNode refuses a report about a start the gateway did not hand to
// this machine for this owner.
func (s *Store) VerifyStartNode(nodeID, ref, owner string) error {
	if ref == "" {
		return reject("a start reference is required")
	}
	var rn, ro string
	start, err := dbworkers.StartNodeOwner(s.db, ref)
	if errors.Is(err, sql.ErrNoRows) {
		return reject("start %s is not tracked", ref)
	}
	if err != nil {
		return err
	}
	rn, ro = start.NodeID, start.Owner
	if rn != nodeID || ro != owner {
		return reject("start %s does not belong to this machine and owner", ref)
	}
	return nil
}

// keepStartRequest keeps what an automatic start asked for.
func (s *Store) KeepStartRequest(ref string, p protocol.WorkerStartFrame) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return dbworkers.SetStartRequest(s.db, ref, string(raw))
}

// untrackStart removes an open start the machine did not take.
func (s *Store) UntrackStart(nodeID, ref string) error {
	return dbworkers.DeleteOpenStart(s.db, ref, nodeID)
}

// claimStart atomically claims an open start before relaying its task.
// Only the caller that transitions state from 'open' to 'starting' may relay.
func (s *Store) ClaimStart(nodeID, ref string) (bool, error) {
	if ref == "" {
		return true, nil
	}
	claimed, err := dbworkers.ClaimStart(s.db, ref, nodeID)
	if err != nil {
		return false, err
	}
	return claimed, nil
}

// unclaimStart sets a starting start back to 'open' if relaying the task fails,
// allowing the daemon's subsequent not_started report to declare it not started.
func (s *Store) UnclaimStart(nodeID, ref string) error {
	if ref == "" {
		return nil
	}
	return dbworkers.UnclaimStart(s.db, ref, nodeID)
}

// closeStart closes an open start of this machine: its worker is running and
// got its task. A start that is not open, or unknown, is left as it is.
func (s *Store) CloseStart(nodeID, ref, sessionID string) error {
	if ref == "" {
		return nil
	}
	return dbworkers.CloseStart(s.db, ref, nodeID, sessionID, s.now().UnixNano())
}

// abandonStart ends an open start that will never be a worker and needs no
// notice, because the caller already knows: the machine refused the launch, or
// the owner cancelled the queued start.
func (s *Store) AbandonStart(nodeID, ref string) error {
	if ref == "" {
		return nil
	}
	return dbworkers.AbandonStart(s.db, ref, nodeID, s.now().UnixNano())
}

// declareNotStarted ends an open start of this machine, once, and stores the
// notice for its owner in the same transaction: a crash or a storage error
// leaves the start open, so the report can be made again. It returns the
// record, the notice when one was stored, and whether this call ended the start.
//
// An unknown reference, or a start of another machine, comes back with an empty
// rec.Ref and the caller refuses it. A start that is closed cannot be declared
// not started: the worker is running. A start already declared returns false.
func (s *Store) DeclareNotStarted(nodeID, ref, host, reason string) (rec WorkerStart, notice protocol.Message, noticed, first bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return
	}
	defer tx.Rollback()
	facts, err := dbworkers.StartRecord(tx, ref, nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return WorkerStart{}, notice, false, false, nil
	}
	if err != nil {
		return WorkerStart{}, notice, false, false, err
	}
	rec = WorkerStart{Ref: facts.Ref, NodeID: facts.NodeID, Owner: facts.Owner, Project: facts.Project,
		Harness: facts.Harness, Permissions: facts.Permissions, State: facts.State}
	switch rec.State {
	case "not_started":
		return rec, notice, false, false, nil
	case "closed":
		return rec, notice, false, false, reject("the worker of start %s is running, so it did start", ref)
	}
	why := notStartedReasonText(reason)
	if why == "" {
		why = "the machine gave no reason"
	}
	if err = dbworkers.DeclareStartNotStarted(tx, ref, s.now().UnixNano(), why); err != nil {
		return
	}
	notice, noticed, err = s.notStartedNotice(tx, rec, host, reason)
	if err != nil {
		return
	}
	if err = tx.Commit(); err != nil {
		return rec, protocol.Message{}, false, false, err
	}
	return rec, notice, noticed, true, nil
}

// OpenStarts counts the starts that are still open: the gateway has not heard
// that they became workers or that they did not. A start whose end the gateway
// should have been told of must not stay here.
func (s *Store) OpenStarts() (int, error) {
	return dbworkers.OpenStartCount(s.db)
}

// authorizeWorkerTask accepts a marker from the worker's machine, or from
// the owner's machine relaying a start the gateway gave that worker's host.
func (s *Store) AuthorizeWorkerTask(senderNode string, p protocol.MsgSend) (bool, error) {
	var host, owner string
	recipient, err := dbworkers.RecipientWorkerNode(s.db, p.Recipient)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	host, owner = recipient.NodeID, recipient.Owner
	if owner != p.Sender {
		return false, nil
	}
	if host == senderNode {
		return true, nil
	}
	if p.WorkerTaskRef == "" {
		return false, nil
	}
	n, err := dbworkers.CountStartBound(s.db, p.WorkerTaskRef, host, owner, p.Recipient)
	return n != 0, err
}

const defaultUnknownStartTimeout = 10 * time.Minute

// ExpireStarts ends the starts that their machine will not report. It closes
// unknown launches (timed out or disconnected) that have been open past the
// timeout, with one not-started notice each. Then endLostStarts ends the rest.
func (s *Store) ExpireStarts(unknownTimeout time.Duration) ([]protocol.Message, error) {
	if unknownTimeout <= 0 {
		unknownTimeout = defaultUnknownStartTimeout
	}
	now := s.now()
	var notices []protocol.Message

	unknownCutoff := now.Add(-unknownTimeout).UnixNano()
	stale, err := dbworkers.UnknownStarts(s.db, unknownCutoff)
	if err != nil {
		return nil, err
	}
	for _, u := range stale {
		host := s.deps.Hostname(u.NodeID)
		_, n, noticed, first, err := s.DeclareNotStarted(u.NodeID, u.Ref, host, "the machine did not confirm starting the worker")
		if err == nil && first && noticed {
			notices = append(notices, n)
		}
	}
	if err := s.endLostStarts(now); err != nil {
		return notices, err
	}

	return notices, nil
}

// endLostStarts ends the starts that no report will close. A machine that dies
// in the middle of a launch never reports its start, and the end of the worker
// is the only trace left. The gateway ends such a start as not started, with the
// reason: the task never reached it. It also ends an open start that is past
// startLimit and whose bound session is not online, since no live worker waits on
// it. A start with no session is left alone: an older machine may be queuing it.
// No notice goes out for these: the owner would hear of a start that ended long
// ago.
func (s *Store) endLostStarts(now time.Time) error {
	if _, err := dbworkers.EndStartsOfEndedWorkers(s.db, now.UnixNano(), reasonWorkerEnded); err != nil {
		return err
	}
	_, err := dbworkers.EndStaleStarts(s.db, now.Add(-startLimit).UnixNano(), now.UnixNano(), reasonNeverConfirmed)
	return err
}

// resetStartingStarts resets any starts left in 'starting' state back to 'open'
// when the gateway restarts.
func (s *Store) ResetStartingStarts() error {
	return dbworkers.ResetStartingStarts(s.db)
}
