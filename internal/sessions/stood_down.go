package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/niparis/agent-net/internal/org"
	"github.com/niparis/agent-net/internal/protocol"
)

// Why a session was stood down. The value is stored in sessions.stood_down.
const (
	StoodDownStopped = org.StoodDownStopped
	StoodDownMerger  = org.StoodDownMerger
	StoodDownLead    = org.StoodDownLead
)

// StandDownTx marks a session stood down for why. The body lives in internal/org.
func StandDownTx(q Execer, session, why, successor string) error {
	return org.StandDownTx(q, session, why, successor)
}

// ClearStoodDownTx ends the mark of a session that works again. The body lives in internal/org.
func ClearStoodDownTx(q Execer, session string) error {
	return org.ClearStoodDownTx(q, session)
}

// MarkSessionStopped records that the owner or the CTO stopped a session on
// purpose. Only the machine that holds the session may say so.
func (s *Store) MarkSessionStopped(nodeID, session string) error {
	var node string
	err := s.db.QueryRow(`SELECT node_id FROM sessions WHERE id=?`, session).Scan(&node)
	if errors.Is(err, sql.ErrNoRows) {
		return reject("unknown session %s", session)
	}
	if err != nil {
		return err
	}
	if node != nodeID {
		return reject("only the machine that holds a session can mark it stopped")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = StandDownTx(tx, session, StoodDownStopped, ""); err != nil {
		return err
	}
	// A stopped lead hands the lead to a live session of its Agent (I1).
	if err = s.keepLeadOfSessionTx(tx, session); err != nil {
		return err
	}
	return tx.Commit()
}

// WakeBlocked tells whether nothing may wake the session: it is archived, or
// stood down. A lookup error blocks the wake.
func (s *Store) WakeBlocked(session string) bool {
	var blocked bool
	err := s.db.QueryRow(`SELECT archived_at<>0 OR stood_down<>'' FROM sessions WHERE id=?`, session).Scan(&blocked)
	return err != nil || blocked
}

// ClearStoppedTx lifts a stop when the owner or the CTO sends the session a
// deliberate request. The decision is made at send time: mail queued before
// the stop leaves the mark, so a reconnect cannot wake the session for it, and
// a request from anyone else leaves it too. An archived session keeps its
// mark, since nothing wakes it.
func ClearStoppedTx(q Execer, m protocol.Message, fromOwnerOrCTO bool) error {
	if !fromOwnerOrCTO || m.Type != protocol.TypeRequest {
		return nil
	}
	_, err := q.Exec(`UPDATE sessions SET stood_down='', stood_down_for='' WHERE id=? AND stood_down=? AND archived_at=0`, m.To, StoodDownStopped)
	return err
}

// StoodDown reads why a session was stood down and who took over its work.
// why is empty when it was not.
type StoodDown struct {
	why, successor, project, name string
	online, archived              bool
}

func readStoodDown(q Queryer, repoSQL, session string) (StoodDown, bool, error) {
	var d StoodDown
	err := q.QueryRow(`SELECT s.stood_down, s.stood_down_for, `+repoSQL+`,
		COALESCE(NULLIF(s.name,''),NULLIF(s.title,''),s.id), s.online<>0, s.archived_at<>0
		FROM sessions s WHERE s.id=?`, session).Scan(&d.why, &d.successor, &d.project, &d.name, &d.online, &d.archived)
	if errors.Is(err, sql.ErrNoRows) {
		return d, false, nil
	}
	return d, err == nil, err
}

// ReadStoodDown reads why a session was stood down and who took over its work.
// why is empty when it was not.
func (s *Store) ReadStoodDown(session string) (StoodDown, bool, error) {
	return readStoodDown(s.db, s.sessionRepoSQL(), session)
}

// StoodDownTarget finds where a message for a stood-down offline session goes:
// the session that took over its work, followed through replacements, or else
// the lead session of its project. A successor that is itself stood down and
// offline passes the message on in the same way. target is empty when the
// session is not stood down, or when no other session can take the message
// (the session is its own project's lead, or the chain loops); the message
// then waits, and nothing wakes the session.
func (s *Store) StoodDownTarget(session string) (target, note string, err error) {
	first, ok, err := readStoodDown(s.db, s.sessionRepoSQL(), session)
	if err != nil || !ok || first.why == "" || first.online {
		return "", "", err
	}
	seen := map[string]bool{session: true}
	d := first
	for range MaxReplaceChain {
		next, asLead := "", false
		if d.successor != "" {
			if next, _, err = LiveSession(s.db, d.successor); err != nil {
				return "", "", err
			}
			// An archived successor took over nothing.
			if nd, ok, err := readStoodDown(s.db, s.sessionRepoSQL(), next); err != nil {
				return "", "", err
			} else if !ok || nd.archived {
				next = ""
			}
		}
		if next == "" || seen[next] {
			next, err = s.projectLeadAddress(d.project)
			if err != nil {
				return "", "", err
			}
			asLead = true
		}
		if next == "" || seen[next] {
			return "", "", nil
		}
		nd, ok, err := readStoodDown(s.db, s.sessionRepoSQL(), next)
		if err != nil {
			return "", "", err
		}
		if !ok || nd.archived {
			return "", "", nil
		}
		if nd.why == "" || nd.online {
			return next, redirectNote(session, first, nd.name, next, asLead), nil
		}
		seen[next] = true
		d = nd
	}
	return "", "", nil
}

// projectLeadAddress is where a message for a project's lead goes: the lead
// session that lead routing picks, or empty when the project has none.
func (s *Store) projectLeadAddress(project string) (string, error) {
	if project == "" {
		return "", nil
	}
	id, err := org.LeadAddressSessionQ(s.db, project, s.now())
	var rej org.Rejection
	if errors.As(err, &rej) || errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// redirectNote is agent-net's line on a message that went to another session
// than the one it was sent to: who it was for, why it moved, and why this
// session got it.
func redirectNote(session string, d StoodDown, toName, to string, asLead bool) string {
	role := "the session that took over its work"
	if asLead {
		role = "the lead of its project"
	}
	return fmt.Sprintf("This message was sent to %s (%s), which is offline and is not woken because %s. agent-net delivered it to you, %s (%s), as %s. Act on it or pass it on.",
		d.name, session, d.Reason(), toName, to, role)
}

// reason says in words why nothing wakes the session.
func (d StoodDown) Reason() string {
	switch d.why {
	case StoodDownStopped:
		return "the owner or the CTO stopped it"
	case StoodDownMerger:
		if d.successor == "" {
			return "it is no longer the project's merger"
		}
		return "its merger role moved to another session"
	case StoodDownLead:
		return "its lead role moved to another session"
	}
	if d.archived {
		return "it was archived"
	}
	return ""
}

// RedirectReceipt is the sender's line for a message that dispatch moved
// from a stood-down session, or empty when it did not move.
func (s *Store) RedirectReceipt(m protocol.Message) (string, error) {
	var to string
	var moved bool
	err := s.db.QueryRow(`SELECT recipient, redirect_note<>'' FROM messages WHERE id=?`, m.ID).Scan(&to, &moved)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (!moved || to == m.To) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	d, _, err := readStoodDown(s.db, s.sessionRepoSQL(), m.To)
	if err != nil {
		return "", err
	}
	name, err := s.sessionDisplayName(to)
	if err != nil {
		return "", err
	}
	if name == "" {
		name = to
	}
	return fmt.Sprintf("%s is offline and is not woken because %s; agent-net gave the message to %s (%s).", d.name, d.Reason(), name, to), nil
}

// RedirectStoodDown moves a message that waits for a stood-down offline
// session to the session StoodDownTarget names, and records the note the
// recipient sees. moved is false when the message stays where it is.
func (s *Store) RedirectStoodDown(m protocol.Message) (protocol.Message, bool, error) {
	target, note, err := s.StoodDownTarget(m.To)
	// A message is never handed back to its own sender: a lead's reply to a
	// stood-down session that falls to that same lead waits instead.
	if err != nil || target == "" || target == m.To || target == m.From {
		return m, false, err
	}
	res, err := s.db.Exec(`UPDATE messages SET recipient=?, redirect_note=? WHERE id=? AND recipient=? AND state IN `+UndeliveredStates,
		target, note, m.ID, m.To)
	if err != nil {
		return m, false, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return m, false, err
	}
	m.To = target
	return m, true, nil
}

// RedirectNoteOf is the stored redirect note of a message, or empty.
func (s *Store) RedirectNoteOf(id string) (string, error) {
	var note string
	err := s.db.QueryRow(`SELECT redirect_note FROM messages WHERE id=?`, id).Scan(&note)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return note, err
}

// PendingFor lists the messages that still wait for a session.
func (s *Store) PendingFor(session string) ([]protocol.Message, error) {
	return s.queryMessages(`WHERE m.recipient=? AND m.state='stored' AND m.expires_at>? ORDER BY m.created_at,m.rowid`,
		session, s.now().UnixNano())
}

// StandDownStopped marks a session stopped for its machine and passes the
// messages that already wait for it on, as dispatch does for later ones.
func (c *Coordinator) StandDownStopped(ctx context.Context, nodeID, session string) error {
	if err := c.store.MarkSessionStopped(nodeID, session); err != nil {
		return err
	}
	c.DispatchWaitingFor(ctx, session)
	return nil
}

// DispatchWaitingFor dispatches the messages that wait for a session, so those
// for a session just stood down move to its successor at once.
func (c *Coordinator) DispatchWaitingFor(ctx context.Context, session string) {
	pending, err := c.store.PendingFor(session)
	if err != nil {
		c.logLine("error", "where", "dispatch pending", "session", session, "err", err)
		return
	}
	for _, m := range pending {
		// These messages were sent before the stop. The owner stopped the
		// session knowing they wait, so they move on and do not wake it.
		c.dispatch(ctx, m)
	}
}
