package gateway

import (
	"database/sql"
	"errors"
	"strings"
	"sync"

	dbmessages "github.com/niparis/agent-net/internal/db/messages"
	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	"github.com/niparis/agent-net/internal/protocol"
)

// The SQL of the messages domain, the tables messages, deliveries and
// delivery_retries, is in internal/db/messages. This file holds the store
// methods that use it: the business rules stay here, the statements there.

// msgSelect is the text of the messages-domain row select.
const msgSelect = dbmessages.SelectSQL

func scanMessage(sc interface{ Scan(...any) error }) (protocol.Message, error) {
	return dbmessages.ScanMessage(sc)
}

// The statements the plan tests explain. They are hand-written in
// internal/db/messages/dynamic.go, which is what lets a test read their text.
const (
	sqlReplyBatch            = dbmessages.SQLReplyBatch
	sqlHoldCarried           = dbmessages.SQLHoldCarried
	sqlHoldPlain             = dbmessages.SQLHoldPlain
	sqlHoldRetries           = dbmessages.SQLHoldRetries
	sqlReleaseCarried        = dbmessages.SQLReleaseCarried
	sqlReleaseRetries        = dbmessages.SQLReleaseRetries
	sqlReportCarried         = dbmessages.SQLReportCarried
	sqlExpireHeldNoteCarried = dbmessages.SQLExpireHeldNoteCarried
	sqlExpireOriginals       = dbmessages.SQLExpireOriginals
)

// message returns the message the WHERE clause picks.
func (s *Store) message(q dbmessages.DBTX, where string, args ...any) (protocol.Message, bool, error) {
	return dbmessages.ByWhere(q, where, args...)
}

// Message returns one message by its id.
func (s *Store) Message(id string) (protocol.Message, bool, error) {
	return dbmessages.ByID(s.db, id)
}

// Messages lists recent messages (newest first) that involve a session, or any
// session of the node when sessionID is empty.
func (s *Store) Messages(nodeID string, q protocol.QueryMessages) ([]protocol.Message, error) {
	messages, _, err := s.MessagesPage(nodeID, q)
	return messages, err
}

// MessagesPage lists one page of the messages that involve a session of the
// node, newest first, with the total.
func (s *Store) MessagesPage(nodeID string, q protocol.QueryMessages) ([]protocol.Message, int, error) {
	if q.Limit <= 0 || q.Limit > 200 {
		q.Limit = 50
	}
	if q.SessionID != "" {
		owner, err := s.SessionNode(q.SessionID)
		if err != nil {
			return nil, 0, err
		}
		if owner != nodeID {
			return nil, 0, reject("unknown session %q", q.SessionID)
		}
	}
	return dbmessages.MessagesPage(s.db, nodeID, q)
}

// sessionMessagesMatchedSQL is the thread of one session as a CTE. It is built
// at run time, in the messages domain.
func sessionMessagesMatchedSQL(sessionID, conversationID string) (string, []any) {
	return dbmessages.MatchedSessionSQL(sessionID, conversationID)
}

// sessionMessagesMatchedPeerSQL is the same CTE with a peer filter.
func sessionMessagesMatchedPeerSQL(sessionID, conversationID, peer string, peerIDs []string) (string, []any) {
	return dbmessages.MatchedSessionPeerSQL(sessionID, conversationID, peer, peerIDs)
}

// conversationsNormalWhere is the stored-row filter of a thread list, over one
// table alias.
func conversationsNormalWhere(alias string) string {
	return dbmessages.ConversationsNormalWhere(alias)
}

// conversationsPageSQL is one keyset page of stored threads.
func conversationsPageSQL(normalWhere, systemWhere, cursor string, limit int) (string, []any) {
	return dbmessages.ConversationsPageSQL(normalWhere, systemWhere, cursor, limit)
}

// ConversationsPage lists every stored thread on the gateway, newest activity
// first, with a keyset cursor. The caller is the owner, so it is not limited to
// one machine's sessions (docs/security.md). Peer threads group by pair_gid
// through messages_pair_gid. Workers are grouped under "worker:<session>" and
// read through the sender and recipient indexes, so a worker with a started, a
// task and a hand-back notice has one row, not three. The gateway does the
// grouping and filtering, never the screen.
func (s *Store) ConversationsPage(q protocol.QueryConversations) (protocol.ConversationPage, error) {
	if q.Limit <= 0 || q.Limit > 500 {
		q.Limit = 50
	}
	// Read the version before the rows. A write that lands between the two is
	// then newer than the version the caller keeps, so the next poll reads
	// again instead of keeping rows that miss it.
	version := s.conversationsVersion()
	if q.IfVersion != 0 && q.Cursor == "" && q.IfVersion == version {
		return protocol.ConversationPage{Version: version, NotModified: true}, nil
	}
	page, err := dbmessages.ConversationsPage(s.db, q)
	if err == nil {
		// The worker rows carry their caller and task from the session store,
		// which the messages domain does not own.
		err = s.fillWorkerRows(page.Conversations)
	}
	page.Version = version
	return page, err
}

// fillWorkerRows fills the caller and task of the worker rows of one page. It
// reads the first task message of every worker, the worker records and the
// caller names in three reads, never two per row.
func (s *Store) fillWorkerRows(rows []protocol.ConversationView) error {
	var sessions []string
	seen := map[string]bool{}
	for i := range rows {
		session, ok := strings.CutPrefix(rows[i].ID, "worker:")
		if !ok || session == "" || seen[session] {
			continue
		}
		seen[session] = true
		sessions = append(sessions, session)
	}
	if len(sessions) == 0 {
		return nil
	}
	first, err := dbmessages.WorkerFirstTasks(s.db, sessions)
	if err != nil {
		return err
	}
	facts, err := dbsessions.WorkerRecords(s.db, sessions)
	if err != nil {
		return err
	}

	// The caller name comes from the session record; the owner's does too when
	// the task message is gone. One read for both sets.
	names := map[string]string{}
	var nameIDs []string
	for _, session := range sessions {
		if caller := first[session].Caller; caller != "" {
			nameIDs = append(nameIDs, caller)
		}
		if owner := facts[session].Owner; owner != "" {
			nameIDs = append(nameIDs, owner)
		}
	}
	if len(nameIDs) > 0 {
		if names, err = dbsessions.Names(s.db, nameIDs); err != nil {
			return err
		}
	}

	for i := range rows {
		session, ok := strings.CutPrefix(rows[i].ID, "worker:")
		if !ok {
			continue
		}
		rows[i].WorkerSession = session
		caller, body := first[session].Caller, first[session].Body
		if body != "" {
			rows[i].Task = dbmessages.ConversationLine(protocol.WorkerTaskSummary(body))
		}
		if caller != "" {
			rows[i].WorkerOwner = caller
			rows[i].From = caller
			rows[i].To = session
			if name := names[caller]; name != "" {
				rows[i].FromName = name
			}
		}
		if rows[i].Task != "" && rows[i].WorkerOwner != "" {
			continue
		}
		f := facts[session]
		if f.Name == "" && f.Owner == "" && f.Task == "" {
			continue
		}
		if rows[i].Task == "" {
			rows[i].Task = dbmessages.ConversationLine(f.Task)
		}
		if rows[i].WorkerOwner == "" && f.Owner != "" {
			rows[i].WorkerOwner = f.Owner
			rows[i].From = f.Owner
			rows[i].To = session
			if name := names[f.Owner]; name != "" {
				rows[i].FromName = name
			}
		}
	}
	return nil
}

// ConversationMessages returns every stored message of one conversation,
// newest first. A "worker:<session>" ID returns every message that involves
// that worker, including the lifecycle notices the list hides. The caller is
// the owner, so it is not limited to one machine's sessions. Agents keep the
// node-scoped MessagesPage read.
func (s *Store) ConversationMessages(conversationID string, limit int) ([]protocol.Message, error) {
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	return dbmessages.ConversationMessages(s.db, conversationID, limit)
}

// recipientOf returns the recipient session of a message, or "".
func (s *Store) recipientOf(id string) string {
	to, _ := dbmessages.MessageRecipient(s.db, id)
	return to
}

// logStep writes the line for a later delivery step of a message.
func (s *Store) logStep(event, id string, extra ...any) {
	conv, to, typ, _ := dbmessages.MessageLogFields(s.db, id)
	kv := []any{"msg", id, "conv", conv, "type", typ, "to", to}
	if to != "" {
		host, _ := dbsessions.On(s.db).SessionHostname(stmtCtx, to)
		kv = append(kv, "to_host", host)
		if busy := s.busyForSeconds(to, s.now().UnixNano()); busy > 0 {
			kv = append(kv, "recipient_busy_s", busy)
		}
	}
	s.logf(event, append(kv, extra...)...)
}

var pendingEmptyKeys = []string{
	"messages",
	"sessions.node_id",
	"sessions.online",
	"sessions.harness",
	"sessions.native_id",
	"sessions.worker_stopped_at",
}

type pendingEmptyKey struct {
	nodeID            string
	includeDispatched bool
}

// pendingEmptyCache remembers (nodeID, includeDispatched) queries that returned
// zero undelivered messages while their stamps and start holds are unchanged.
type pendingEmptyCache struct {
	mu           sync.Mutex
	stamp        uint64
	holdsVersion uint64
	empty        map[pendingEmptyKey]bool
}

// Pending returns undelivered messages for the node's online sessions, oldest first.
func (s *Store) Pending(nodeID string, includeDispatched bool) ([]protocol.Message, error) {
	if err := s.retireObsoleteNotices(); err != nil {
		return nil, err
	}
	if _, err := s.ExpireSessionAgentStarts(); err != nil {
		return nil, err
	}
	var stamp, holdsVer uint64
	pkey := pendingEmptyKey{nodeID: nodeID, includeDispatched: includeDispatched}
	if s.connector != nil {
		stamp = s.readStamp(pendingEmptyKeys)
		holdsVer = s.sessions().HoldsVersion()
		c := &s.pendingEmpty
		c.mu.Lock()
		hit := c.stamp == stamp && c.holdsVersion == holdsVer && c.empty[pkey]
		c.mu.Unlock()
		if hit {
			return nil, nil
		}
	}
	held, args := s.heldSQL("r")
	out, err := dbmessages.Pending(s.db, nodeID, includeDispatched, held, args, s.now().UnixNano())
	if err != nil {
		return nil, err
	}
	filtered := out[:0]
	for _, m := range out {
		m, current, err := s.currentHandback(m)
		if err != nil {
			return nil, err
		}
		if !current {
			continue
		}
		filtered = append(filtered, m)
	}
	if s.connector != nil && len(filtered) == 0 && s.readStamp(pendingEmptyKeys) == stamp && s.sessions().HoldsVersion() == holdsVer {
		c := &s.pendingEmpty
		c.mu.Lock()
		if c.stamp != stamp || c.holdsVersion != holdsVer || c.empty == nil {
			c.stamp = stamp
			c.holdsVersion = holdsVer
			c.empty = map[pendingEmptyKey]bool{}
		}
		c.empty[pkey] = true
		c.mu.Unlock()
	}
	return filtered, nil
}

// MarkDispatched moves a stored message to dispatched and says so.
func (s *Store) MarkDispatched(id string) error {
	n, err := dbmessages.MarkDispatched(s.db, id)
	if err == nil && n == 1 {
		s.Event("msg.dispatched", "", s.recipientOf(id), id, "")
		s.logStep("msg.dispatched", id)
	}
	return err
}

// UnmarkDispatched puts a message back to stored when the write to the node
// failed, so the next dispatch sends it again.
func (s *Store) UnmarkDispatched(id string) {
	dbmessages.UnmarkDispatched(s.db, id)
}

// ApplyDelivery records a daemon's report. A message that is already replied,
// expired or failed keeps its state.
func (s *Store) ApplyDelivery(id, state, detail string) error {
	_, _, err := s.ApplyDeliveryReport(id, state, detail)
	return err
}

// HoldDelivery records that Claude Code kept a delivered message for review.
// It is not delivered, and it does not open a held ask:
// the owner releases it in the Claude session, not at the gateway. A batch
// carrier carries every original with it, so the whole batch is held. A later
// delivered report is not a release and leaves the hold; ReleaseDelivery is.
func (s *Store) HoldDelivery(id, detail string) error {
	now := s.now().UnixNano()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := dbmessages.InsertDelivery(tx, id, protocol.StateHeldBySession, detail, now); err != nil {
		return err
	}
	carrier, err := batchScope(tx, id)
	if err != nil {
		return err
	}
	var n int64
	if carrier {
		n, err = dbmessages.HoldCarried(tx, id, protocol.StateHeldBySession)
	} else {
		n, err = dbmessages.HoldPlain(tx, protocol.StateHeldBySession, id)
	}
	if err != nil {
		return err
	}
	if n == 0 {
		return reject("message is not waiting for a delivery report")
	}
	if carrier {
		err = dbmessages.HoldRetries(tx, id)
	} else {
		err = dbmessages.DeleteRetry(tx, id)
	}
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.Event("msg."+protocol.StateHeldBySession, "", s.recipientOf(id), id, detail)
	s.logStep("msg."+protocol.StateHeldBySession, id, "detail", detail)
	return nil
}

// ReleaseDelivery records that the owner released a held message in the
// Claude session. It is the only report that moves a message out of
// held_by_session; a late delivered report is a repeat, not a release. A
// released batch carrier releases every original it carries.
func (s *Store) ReleaseDelivery(id, detail string) error {
	now := s.now().UnixNano()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := dbmessages.InsertDelivery(tx, id, protocol.StateDelivered, detail, now); err != nil {
		return err
	}
	n, err := dbmessages.ReleaseHeldDelivery(tx, protocol.StateDelivered, id, protocol.StateHeldBySession)
	if err != nil {
		return err
	}
	if n == 0 {
		return reject("message is not held by the session")
	}
	carrier, err := batchScope(tx, id)
	if err != nil {
		return err
	}
	if carrier {
		if err := dbmessages.ReleaseCarried(tx, id, protocol.StateDelivered, protocol.StateHeldBySession); err != nil {
			return err
		}
		err = dbmessages.ReleaseRetries(tx, id)
	} else {
		err = dbmessages.DeleteRetry(tx, id)
	}
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.Event("msg."+protocol.StateDelivered, "", s.recipientOf(id), id, detail)
	s.logStep("msg."+protocol.StateDelivered, id, "detail", detail, "note", "released")
	return nil
}

// ApplyDeliveryReport is ApplyDelivery that also returns the notice to the
// sender, stored in the same transaction, when the report leaves the message
// failed for good (W4.3), or delivers a request to a session that waits for
// its user (decision 0057). The caller dispatches it.
func (s *Store) ApplyDeliveryReport(id, state, detail string) (notice protocol.Message, noticed bool, err error) {
	if state != protocol.StateDelivered && state != protocol.StateFailed && state != protocol.StateDispatched {
		return notice, false, reject("delivery state must be dispatched, delivered or failed")
	}
	now := s.now().UnixNano()
	tx, err := s.db.Begin()
	if err != nil {
		return notice, false, err
	}
	defer tx.Rollback()
	if err := dbmessages.InsertDelivery(tx, id, state, detail, now); err != nil {
		return notice, false, err
	}
	// A held message moves only on ReleaseDelivery: a repeated delivered
	// report is not a release and keeps the hold.
	n, err := dbmessages.ApplyDeliveryState(tx, state, id)
	if err != nil {
		return notice, false, err
	}
	if n == 1 {
		if state == protocol.StateFailed && retryableFailure(detail) {
			attempts, err := dbmessages.RetryAttempts(tx, id)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return notice, false, err
			}
			attempts++
			if err := dbmessages.UpsertRetry(tx, id, attempts, now+int64(retryDelay(attempts))); err != nil {
				return notice, false, err
			}
		} else if state != protocol.StateDispatched {
			if err := dbmessages.DeleteRetry(tx, id); err != nil {
				return notice, false, err
			}
		}
		// A batch message reports for every original message it carries. A
		// withdrawn original keeps its state.
		if state == protocol.StateDelivered || state == protocol.StateFailed {
			carrier, err := batchScope(tx, id)
			if err != nil {
				return notice, false, err
			}
			if carrier {
				if err := dbmessages.ReportCarried(tx, id, state); err != nil {
					return notice, false, err
				}
			}
		}
		// A failure that is not retried is final: tell the sender once.
		if state == protocol.StateFailed && !retryableFailure(detail) {
			if notice, noticed, err = s.failureNotice(tx, id, detail); err != nil {
				return protocol.Message{}, false, err
			}
		}
	}
	if err = tx.Commit(); err != nil {
		return protocol.Message{}, false, err
	}
	// A report that kept the state is not news for the screens: a late
	// delivered report must not turn a held message back to delivered.
	if n == 1 {
		s.Event("msg."+state, "", s.recipientOf(id), id, detail)
	}
	note := ""
	if n == 0 {
		note = "state_kept" // already replied, expired or failed
	}
	s.logStep("msg."+state, id, "detail", detail, "note", note)
	if noticed {
		s.logMessage(notice)
	}
	return notice, noticed, err
}

// heldExpiredDetail is what a sender reads when a message held by Claude Code
// expired without a release. Claude Code writes no entry when it drops a held
// message, so agent-net cannot claim it was seen.
const heldExpiredDetail = "held by Claude Code and never released; it expired, so it may never have been seen"

// Expire marks overdue undelivered messages expired and returns how many. A
// message held by Claude Code has no other end: if the owner never releases it,
// it expires like any other undelivered message.
func (s *Store) Expire() (int, error) {
	now := s.now().UnixNano()
	// The failed branch starts from delivery_retries, which holds only the
	// few messages waiting for a retry, so no branch scans messages.
	ids, err := dbmessages.ExpireDue(s.db, now)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		expired, err := s.expireMessage(id, now)
		if err != nil {
			return n, err
		}
		if expired {
			n++
			s.Event("msg.expired", "", s.recipientOf(id), id, "")
			s.logStep("msg.expired", id)
		}
	}

	return n, nil
}

// batchScope skips the recursive walk for ordinary messages.
func batchScope(q dbmessages.DBTX, id string) (carrier bool, err error) {
	return dbmessages.BatchCarrier(q, id)
}

func (s *Store) expireMessage(id string, now int64) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	m, ok, err := s.message(tx, "m.id=?", id)
	if err != nil || !ok {
		return false, err
	}
	carrier := len(m.Batch) > 0
	if m.State == protocol.StateHeldBySession {
		// Keep why it ended: a held message may never have been seen, and the
		// sender reads that detail in its own list.
		if carrier {
			err = dbmessages.ExpireHeldNoteCarried(tx, protocol.StateExpired, heldExpiredDetail, now, id, id,
				protocol.StateHeldBySession, protocol.StateExpired)
		} else {
			err = dbmessages.InsertExpiredDeliveryNote(tx, id, heldExpiredDetail, now)
		}
		if err != nil {
			return false, err
		}
	}
	count, err := dbmessages.ExpireMessage(tx, id, now)
	if err != nil || count == 0 {
		return false, err
	}
	// The originals of a batch expire with it.
	if carrier {
		if err = dbmessages.ExpireOriginals(tx, id); err != nil {
			return false, err
		}
	}
	if err = dbmessages.DeleteRetry(tx, id); err != nil {
		return false, err
	}
	var notice protocol.Message
	noticed := false
	if m.State == protocol.StateHeld {
		// The held path answers the sender with its own reply.
		holdKind, err := dbmessages.MessageHoldKind(tx, m.ID)
		if err != nil {
			return false, err
		}
		if holdKind != "" {
			if err = s.heldReply(tx, m, "your request expired while waiting for the CTO rate window", "expired"); err != nil {
				return false, err
			}
		} else {
			if err = s.heldReply(tx, m, "your request expired while awaiting your user", "expired"); err != nil {
				return false, err
			}
		}
	} else if notice, noticed, err = s.expiryNotice(tx, m); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	if noticed {
		s.logMessage(notice)
	}
	return true, nil
}

// heldReply writes a gateway-generated response in the same transaction as the decision.
func (s *Store) heldReply(tx *sql.Tx, m protocol.Message, body, reason string) error {
	now := s.now()
	id := protocol.NewID("m")
	reply := protocol.Message{
		ID: id, ConversationID: m.ConversationID, ParentID: m.ID, From: m.To, To: m.From,
		Type: protocol.TypeReply, Body: body, Hop: m.Hop + 1, IdempotencyKey: "held-" + reason + "-" + m.ID,
		CreatedAt: now, ExpiresAt: now.Add(protocol.DefaultTTL), State: protocol.StateStored,
	}
	if err := dbmessages.InsertHeldReply(tx, reply); err != nil {
		return err
	}
	s.event(tx, "msg.stored", "", m.To, id, "type=reply")
	return nil
}
