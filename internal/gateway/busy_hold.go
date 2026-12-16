package gateway

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	dbmessages "github.com/niparis/agent-net/internal/db/messages"
	"github.com/niparis/agent-net/internal/protocol"
)

// BusyHoldLimit is how long a message waits for a session that stays busy.
// After this the gateway delivers the held messages anyway, so a session that
// is stuck reporting busy is not starved (decision 0130, part c).
const BusyHoldLimit = 30 * time.Minute

// busyHoldEligible tells whether the gateway should keep a message for this
// recipient instead of pushing it into the session now. Workers are left out:
// their daemon already queues messages for the turn.
func (s *Store) busyHoldEligible(recipient string) (bool, error) {
	a, ok, err := s.Agent(recipient)
	if err != nil || !ok {
		return false, err
	}
	if !a.Online || a.Worker != nil || a.Status != "busy" {
		return false, nil
	}
	switch a.Harness {
	case "bot", protocol.OwnerHarness, "cto":
		return false, nil
	}
	return true, nil
}

// HoldForBusy keeps a stored message at the gateway because its recipient is
// in a turn. It reports whether the message is now held.
func (s *Store) HoldForBusy(m protocol.Message) bool {
	now := s.now().UnixNano()
	n, err := dbmessages.HoldForBusy(s.db, m.ID, now)
	if err != nil {
		s.logf("error", "where", "hold for busy", "msg", m.ID, "err", err)
		return false
	}
	if n != 1 {
		return false
	}
	busy := s.busyForSeconds(m.To, now)
	s.Event("msg.held_busy", "", m.To, m.ID, "")
	s.logStep("msg.held_busy", m.ID, "busy_for_s", busy, "reason", "recipient busy")
	return true
}

// busyForSeconds is how long the session has been in its current busy stretch.
func (s *Store) busyForSeconds(sessionID string, now int64) int64 {
	var since int64
	if err := s.db.QueryRow(`SELECT COALESCE(busy_since,0) FROM sessions WHERE id=?`, sessionID).Scan(&since); err != nil || since <= 0 {
		return 0
	}
	if now < since {
		return 0
	}
	return (now - since) / int64(time.Second)
}

// ReleaseBusyHold builds the messages that deliver what was held for a
// session, ready to dispatch. A message with files goes on its own: the
// daemon takes files only from a message it is handed with its manifest, so a
// file inside a batch would never reach the inbox. The other held messages go
// as one batch. force ignores the current status: the 30-minute fallback uses
// it. It returns no messages when the session is still busy, is offline, or
// has nothing held. The count is the number of held messages released.
func (s *Store) ReleaseBusyHold(sessionID string, force bool) ([]protocol.Message, int, error) {
	if !force {
		// The stored row has online and status. Agent would also compute the
		// org tree, and every changed session report comes through here.
		a, ok, err := s.agentStored(sessionID)
		if err != nil {
			return nil, 0, err
		}
		if !ok || !a.Online || a.Status == "busy" {
			return nil, 0, nil
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	now := s.now()
	held, err := dbmessages.HeldForBusy(tx, sessionID, now.UnixNano())
	if err != nil {
		return nil, 0, err
	}
	if len(held) == 0 {
		return nil, 0, nil
	}
	busy := s.busyForSeconds(sessionID, now.UnixNano())
	var carriers []protocol.Message
	var plain []protocol.Message
	for _, m := range held {
		if len(m.Files) == 0 {
			plain = append(plain, m)
			continue
		}
		if err := dbmessages.ReleaseHeld(tx, m.ID); err != nil {
			return nil, 0, err
		}
		m.HeldForBusy = false
		carriers = append(carriers, m)
	}
	switch {
	case len(plain) == 1:
		if err := dbmessages.ReleaseHeld(tx, plain[0].ID); err != nil {
			return nil, 0, err
		}
		carrier := plain[0]
		carrier.HeldForBusy = false
		carriers = append(carriers, carrier)
	case len(plain) > 1:
		carrier, err := s.insertBusyBatch(tx, sessionID, plain, now)
		if err != nil {
			return nil, 0, err
		}
		carriers = append(carriers, carrier)
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	for _, carrier := range carriers {
		if len(carrier.Batch) > 0 {
			s.Event("msg.batch", "", sessionID, carrier.ID, fmt.Sprintf("messages=%d", len(carrier.Batch)))
			s.logStep("msg.batch", carrier.ID, "count", len(carrier.Batch), "busy_for_s", busy)
			continue
		}
		s.Event("msg.released_busy", "", sessionID, carrier.ID, "")
		s.logStep("msg.released_busy", carrier.ID, "count", 1, "busy_for_s", busy)
	}
	return carriers, len(held), nil
}

// ReleaseOfflineHolds frees the messages held for a session that is no longer
// online. A hold waits for the end of a turn, and a session that ended or lost
// its machine in that turn never reports one, so the hold would wait for the
// 30 minute fallback and then push the message at a session nobody can reach.
// The released messages go through dispatch like any queued message: the
// session is woken, or the sender is told why it is not.
func (s *Store) ReleaseOfflineHolds() ([]protocol.Message, error) {
	now := s.now().UnixNano()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	out, err := dbmessages.HeldOffline(tx, now)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if err := dbmessages.ReleaseHeld(tx, out[i].ID); err != nil {
			return nil, err
		}
		out[i].HeldForBusy = false
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for _, m := range out {
		s.Event("msg.released_offline", "", m.To, m.ID, "")
		s.logStep("msg.released_offline", m.ID, "reason", "recipient offline")
	}
	return out, nil
}

// insertBusyBatch writes the batch message and marks every held message as
// part of it. The batch keeps each original message in its Batch field.
func (s *Store) insertBusyBatch(tx *sql.Tx, sessionID string, held []protocol.Message, now time.Time) (protocol.Message, error) {
	newest := held[0]
	kind := newest.Type
	for _, m := range held {
		if m.Type == protocol.TypeRequest {
			kind = protocol.TypeRequest
			break
		}
	}
	urgent := false
	expires := newest.ExpiresAt
	for _, m := range held {
		urgent = urgent || m.Urgent
		if m.ExpiresAt.Before(expires) {
			expires = m.ExpiresAt
		}
	}
	batchJSON, err := json.Marshal(held)
	if err != nil {
		return protocol.Message{}, err
	}
	carrier := protocol.Message{
		ID: protocol.NewID("m"), ConversationID: newest.ConversationID,
		From: newest.From, To: sessionID, Type: kind, Body: busyBatchBody(held),
		Hop: newest.Hop, IdempotencyKey: "batch-" + protocol.NewID("k"),
		CreatedAt: now.UTC(), ExpiresAt: expires, State: protocol.StateStored,
		FromCTO: newest.FromCTO, OwnerApproved: newest.OwnerApproved,
		Urgent: urgent, Batch: held,
		// Fill the sender's display fields from the newest original, as msgSelect
		// does for every stored message. Without them an adapter says the batch
		// came from a raw session ID with harness "unknown".
		FromName: newest.FromName, FromHarness: newest.FromHarness, FromWorker: newest.FromWorker,
	}
	carrier.ApprovalNote = busyBatchNotes(held)
	if err := dbmessages.InsertBusyBatch(tx, carrier, string(batchJSON)); err != nil {
		return protocol.Message{}, err
	}
	ids := make([]string, 0, len(held))
	for _, m := range held {
		ids = append(ids, m.ID)
	}
	if err := dbmessages.MarkBatchDispatched(tx, carrier.ID, ids); err != nil {
		return protocol.Message{}, err
	}
	return carrier, nil
}

func busyBatchNotes(held []protocol.Message) string {
	var notes []string
	for _, m := range held {
		if m.ApprovalNote != "" {
			notes = append(notes, "message "+m.ID+": "+m.ApprovalNote)
		}
	}
	return strings.Join(notes, "\n[agent-net] ")
}

// busyBatchBody is the one text a session sees for a batch. The header is the
// owner's wording (decision 0130, part d): act on the newest and read the
// older ones as context. Each original message keeps its ID.
func busyBatchBody(held []protocol.Message) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d messages arrived while you were busy. Act on the newest; read the older ones as context.", len(held))
	for i, m := range held {
		name := m.FromName
		if name == "" {
			name = m.From
		}
		fmt.Fprintf(&b, "\n\n--- %d of %d: message %s from %s", i+1, len(held), m.ID, name)
		if m.Urgent {
			b.WriteString(", urgent")
		}
		b.WriteString(" ---\n")
		b.WriteString(m.Body)
	}
	return b.String()
}

// StuckBusySessions lists the sessions with a message that has waited longer
// than BusyHoldLimit while the session keeps reporting busy.
func (s *Store) StuckBusySessions() ([]string, error) {
	now := s.now().UnixNano()
	cutoff := now - int64(BusyHoldLimit)
	return dbmessages.StuckBusy(s.db, cutoff, now)
}

// busyForText is how long a live session has been in its current turn, such as
// "23m". It is "" when the session is not busy.
func busyForText(q leadDB, session string, now time.Time) (string, error) {
	var status string
	var since int64
	err := q.QueryRow(`SELECT COALESCE(status,''),COALESCE(busy_since,0) FROM sessions WHERE id=? AND online=1`, session).Scan(&status, &since)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if status != "busy" || since <= 0 {
		return "", nil
	}
	return durationText(now.Sub(time.Unix(0, since))), nil
}

// setBusySince records the start of a busy stretch, and keeps the start of the
// last one when the session stops being busy, so the release can say how long
// it ran. The caller passes the status the session had before this report.
func setBusySince(tx execer, sessionID, status, previous string, now int64) error {
	switch {
	case status == "busy" && previous != "busy":
		_, err := tx.Exec(`UPDATE sessions SET busy_since=? WHERE id=?`, now, sessionID)
		return err
	case status != "busy":
		_, err := tx.Exec(`UPDATE sessions SET busy_since=0 WHERE id=? AND busy_since<>0`, sessionID)
		return err
	}
	return nil
}

// clearBusySince forgets the start of the last busy stretch after a release.
func (s *Store) clearBusySince(sessionID string) {
	_, _ = s.db.Exec(`UPDATE sessions SET busy_since=0 WHERE id=?`, sessionID)
}
