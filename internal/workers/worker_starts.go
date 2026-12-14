package workers

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// WorkerStart is a start of a worker that the gateway handed to a machine and
// tracks. The reference is the StartRef the gateway chose, which a queued start
// uses as its queue ID. A machine can only report what it was given: a report
// names one of its own tracked starts, and the owner, project and harness of
// the notice come from this record, never from the report.
//
// A start is open until one of two things ends it, once:
//   - closed: the worker is running and its task was sent. The machine can no
//     longer say it never started.
//   - not_started: the machine said it never became a worker.
//   - refused: the brief check refused the start, so no machine ever held it. It
//     is closed when made, and counts the retries of one task (brief_check.go).
type WorkerStart struct {
	Ref, NodeID, Owner, Project, Harness, Permissions, State string
}

// closedStartKeep is how long a closed start stays, counted from the day it
// closed. An open start is never removed: it may still be reported. A start
// that holds the owner's choice stays as long as its worker session.
const closedStartKeep = 30 * 24 * time.Hour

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
	if _, err := s.db.Exec(`DELETE FROM worker_starts WHERE state <> 'open' AND closed_at > 0 AND closed_at < ?`,
		s.now().Add(-closedStartKeep).UnixNano()); err != nil {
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
	_, err := s.db.Exec(`INSERT OR IGNORE INTO worker_starts(ref,node_id,owner,project,harness,permissions,created_at,caller_agent_id,done)
		VALUES(?,?,?,?,?,?,?,(SELECT agent_id FROM sessions WHERE id=?),?)`, ref, nodeID, owner, project, harness, permissions, s.now().UnixNano(), owner, list)
	return err
}

// startDoneForSession reads the done list of the start that became a worker
// session. An older start, or one from a caller that did not use the
// structured brief, has none.
func (s *Store) StartDoneForSession(sessionID string) []string {
	if sessionID == "" {
		return nil
	}
	var raw string
	if err := s.db.QueryRow(`SELECT done FROM worker_starts WHERE session_id=? ORDER BY created_at DESC LIMIT 1`, sessionID).Scan(&raw); err != nil {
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
	_, err := s.db.Exec(`UPDATE worker_starts SET session_id=? WHERE ref=? AND node_id=? AND session_id=''`, sessionID, ref, nodeID)
	return err
}

// markStartUnknown marks an open start as unknown when its launch call timed out
// or disconnected. It stays open until a started or not-started report arrives.
func (s *Store) MarkStartUnknown(nodeID, ref string) error {
	if ref == "" {
		return nil
	}
	_, err := s.db.Exec(`UPDATE worker_starts SET launch_state='unknown' WHERE ref=? AND node_id=? AND state='open'`, ref, nodeID)
	return err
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
	err := s.db.QueryRow(`SELECT node_id, owner, session_id, state FROM worker_starts WHERE ref=?`, ref).Scan(&rn, &ro, &rs, &rstate)
	if errors.Is(err, sql.ErrNoRows) {
		return false, reject("start %s is not tracked", ref)
	}
	if err != nil {
		return false, err
	}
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
	err := s.db.QueryRow(`SELECT node_id, owner FROM worker_starts WHERE ref=?`, ref).Scan(&rn, &ro)
	if errors.Is(err, sql.ErrNoRows) {
		return reject("start %s is not tracked", ref)
	}
	if err != nil {
		return err
	}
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
	_, err = s.db.Exec(`UPDATE worker_starts SET request=? WHERE ref=?`, string(raw), ref)
	return err
}

// untrackStart removes an open start the machine did not take.
func (s *Store) UntrackStart(nodeID, ref string) error {
	_, err := s.db.Exec(`DELETE FROM worker_starts WHERE ref=? AND node_id=? AND state='open'`, ref, nodeID)
	return err
}

// claimStart atomically claims an open start before relaying its task.
// Only the caller that transitions state from 'open' to 'starting' may relay.
func (s *Store) ClaimStart(nodeID, ref string) (bool, error) {
	if ref == "" {
		return true, nil
	}
	res, err := s.db.Exec(`UPDATE worker_starts SET state='starting' WHERE ref=? AND node_id=? AND state='open'`, ref, nodeID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		return false, nil
	}
	return true, nil
}

// unclaimStart sets a starting start back to 'open' if relaying the task fails,
// allowing the daemon's subsequent not_started report to declare it not started.
func (s *Store) UnclaimStart(nodeID, ref string) error {
	if ref == "" {
		return nil
	}
	_, err := s.db.Exec(`UPDATE worker_starts SET state='open' WHERE ref=? AND node_id=? AND state='starting'`, ref, nodeID)
	return err
}

// closeStart closes an open start of this machine: its worker is running and
// got its task. A start that is not open, or unknown, is left as it is.
func (s *Store) CloseStart(nodeID, ref, sessionID string) error {
	if ref == "" {
		return nil
	}
	_, err := s.db.Exec(`UPDATE worker_starts SET state='closed', closed_at=?, session_id=CASE WHEN session_id='' THEN ? ELSE session_id END
		WHERE ref=? AND node_id=? AND (state='open' OR state='starting')`, s.now().UnixNano(), sessionID, ref, nodeID)
	return err
}

// abandonStart ends an open start that will never be a worker and needs no
// notice, because the caller already knows: the machine refused the launch, or
// the owner cancelled the queued start.
func (s *Store) AbandonStart(nodeID, ref string) error {
	if ref == "" {
		return nil
	}
	_, err := s.db.Exec(`UPDATE worker_starts SET state='not_started', closed_at=? WHERE ref=? AND node_id=? AND state='open'`, s.now().UnixNano(), ref, nodeID)
	return err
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
	err = tx.QueryRow(`SELECT ref,node_id,owner,project,harness,permissions,state FROM worker_starts WHERE ref=? AND node_id=?`, ref, nodeID).
		Scan(&rec.Ref, &rec.NodeID, &rec.Owner, &rec.Project, &rec.Harness, &rec.Permissions, &rec.State)
	if errors.Is(err, sql.ErrNoRows) {
		return WorkerStart{}, notice, false, false, nil
	}
	if err != nil {
		return WorkerStart{}, notice, false, false, err
	}
	switch rec.State {
	case "not_started":
		return rec, notice, false, false, nil
	case "closed":
		return rec, notice, false, false, reject("the worker of start %s is running, so it did start", ref)
	}
	if _, err = tx.Exec(`UPDATE worker_starts SET state='not_started', closed_at=? WHERE ref=? AND state IN ('open', 'starting')`, s.now().UnixNano(), ref); err != nil {
		return
	}
	notice, noticed, err = s.deps.NotStartedNotice(tx, rec, host, reason)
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
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM worker_starts WHERE state IN ('open', 'starting')`).Scan(&n)
	return n, err
}

// authorizeWorkerTask accepts a marker from the worker's machine, or from
// the owner's machine relaying a start the gateway gave that worker's host.
func (s *Store) AuthorizeWorkerTask(senderNode string, p protocol.MsgSend) (bool, error) {
	var host, owner string
	err := s.db.QueryRow(`SELECT node_id, CASE WHEN json_valid(worker) THEN COALESCE(json_extract(worker,'$.owner'),'') ELSE '' END FROM sessions WHERE id=? AND worker<>''`, p.Recipient).Scan(&host, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if owner != p.Sender {
		return false, nil
	}
	if host == senderNode {
		return true, nil
	}
	if p.WorkerTaskRef == "" {
		return false, nil
	}
	var n int
	err = s.db.QueryRow(`SELECT COUNT(*) FROM worker_starts WHERE ref=? AND node_id=? AND owner=? AND session_id=?`, p.WorkerTaskRef, host, owner, p.Recipient).Scan(&n)
	return n != 0, err
}

const defaultUnknownStartTimeout = 10 * time.Minute

// ExpireStarts closes unknown launches (timed out or disconnected) that have
// been open past the timeout, with one not-started notice each.
func (s *Store) ExpireStarts(unknownTimeout time.Duration) ([]protocol.Message, error) {
	if unknownTimeout <= 0 {
		unknownTimeout = defaultUnknownStartTimeout
	}
	now := s.now()
	var notices []protocol.Message

	unknownCutoff := now.Add(-unknownTimeout).UnixNano()
	rows, err := s.db.Query(`SELECT ref, node_id FROM worker_starts WHERE state='open' AND launch_state='unknown' AND created_at < ?`, unknownCutoff)
	if err != nil {
		return nil, err
	}
	type target struct{ ref, nodeID string }
	var unknowns []target
	for rows.Next() {
		var t target
		if err := rows.Scan(&t.ref, &t.nodeID); err == nil {
			unknowns = append(unknowns, t)
		}
	}
	rows.Close()

	for _, u := range unknowns {
		host := s.deps.Hostname(u.nodeID)
		_, n, noticed, first, err := s.DeclareNotStarted(u.nodeID, u.ref, host, "the machine did not confirm starting the worker")
		if err == nil && first && noticed {
			notices = append(notices, n)
		}
	}

	return notices, nil
}

// resetStartingStarts resets any starts left in 'starting' state back to 'open'
// when the gateway restarts.
func (s *Store) ResetStartingStarts() error {
	_, err := s.db.Exec(`UPDATE worker_starts SET state='open' WHERE state='starting'`)
	return err
}
