package messages

import (
	"context"
	"database/sql"

	"github.com/niparis/agent-net/internal/protocol"
)

// The statements of queries.sql, called by what they do rather than by the
// sqlc parameter struct each one generated. A *storedb.DB and a *sql.Tx both
// satisfy DBTX, so a caller passes whichever it holds.

// stmtCtx is the context of a statement: these calls have no caller context to
// carry, because the store methods are synchronous.
var stmtCtx = context.Background()

// boolInt maps a nullable bool to the integer the messages table stores.
func boolInt(b *bool) sql.NullInt64 {
	if b == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64Bool(*b), Valid: true}
}

func int64Bool(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// InsertMessage stores the message storeMessage built.
func InsertMessage(q DBTX, m protocol.Message, filesJSON string, workerTask *bool, progress int, progressUntil int64) error {
	return New(q).InsertMessage(stmtCtx, InsertMessageParams{
		ID: m.ID, ConversationID: m.ConversationID, ParentID: m.ParentID, Sender: m.From, Recipient: m.To,
		Type: m.Type, Body: m.Body, Hop: int64(m.Hop), IdemKey: m.IdempotencyKey,
		CreatedAt: m.CreatedAt.UnixNano(), ExpiresAt: m.ExpiresAt.UnixNano(), State: m.State,
		SenderCto: int64Bool(m.FromCTO), OwnerApproved: int64Bool(m.OwnerApproved),
		WorkerTask: boolInt(workerTask), IsOrder: 0, Urgent: int64Bool(m.Urgent),
		HoldKind: "", HoldUntil: 0, Files: filesJSON, Progress: int64(progress), ProgressUntil: progressUntil,
		ApprovalNote: m.ApprovalNote,
	})
}

// InsertNotification stores a gateway notice: no parent beyond the one the
// message carries, hop 0.
func InsertNotification(q DBTX, m protocol.Message) error {
	return New(q).InsertNotification(stmtCtx, notificationParams(m))
}

// InsertNotificationIgnore stores a gateway notice unless the same sender
// already used the idempotency key. It reports whether it stored the row.
func InsertNotificationIgnore(q DBTX, m protocol.Message) (bool, error) {
	res, err := New(q).InsertNotificationIgnore(stmtCtx, InsertNotificationIgnoreParams(notificationParams(m)))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func notificationParams(m protocol.Message) InsertNotificationParams {
	return InsertNotificationParams{
		ID: m.ID, ConversationID: m.ConversationID, ParentID: m.ParentID, Sender: m.From, Recipient: m.To,
		Type: m.Type, Body: m.Body, IdemKey: m.IdempotencyKey,
		CreatedAt: m.CreatedAt.UnixNano(), ExpiresAt: m.ExpiresAt.UnixNano(), State: m.State,
	}
}

// InsertAutomaticMessage stores a message the gateway writes as agent-net.
func InsertAutomaticMessage(q DBTX, m protocol.Message, workerTask *bool) error {
	return New(q).InsertAutomaticMessage(stmtCtx, InsertAutomaticMessageParams{
		ID: m.ID, ConversationID: m.ConversationID, ParentID: m.ParentID, Sender: m.From, Recipient: m.To,
		Type: m.Type, Body: m.Body, IdemKey: m.IdempotencyKey,
		CreatedAt: m.CreatedAt.UnixNano(), ExpiresAt: m.ExpiresAt.UnixNano(), State: m.State,
		WorkerTask: boolInt(workerTask),
	})
}

// InsertBusyBatch stores the carrier of a batch held for a busy session.
func InsertBusyBatch(q DBTX, m protocol.Message, batchJSON string) error {
	return New(q).InsertBusyBatch(stmtCtx, InsertBusyBatchParams{
		ID: m.ID, ConversationID: m.ConversationID, ParentID: m.ParentID, Sender: m.From, Recipient: m.To,
		Type: m.Type, Body: m.Body, Hop: int64(m.Hop), IdemKey: m.IdempotencyKey,
		CreatedAt: m.CreatedAt.UnixNano(), ExpiresAt: m.ExpiresAt.UnixNano(), State: m.State,
		SenderCto: int64Bool(m.FromCTO), OwnerApproved: int64Bool(m.OwnerApproved),
		Urgent: int64Bool(m.Urgent), BatchJson: batchJSON, ApprovalNote: m.ApprovalNote,
	})
}

// InsertHeldReply stores the gateway's reply to a held request.
func InsertHeldReply(q DBTX, m protocol.Message) error {
	return New(q).InsertHeldReply(stmtCtx, InsertHeldReplyParams{
		ID: m.ID, ConversationID: m.ConversationID, ParentID: m.ParentID, Sender: m.From, Recipient: m.To,
		Type: m.Type, Body: m.Body, Hop: int64(m.Hop), IdemKey: m.IdempotencyKey,
		CreatedAt: m.CreatedAt.UnixNano(), ExpiresAt: m.ExpiresAt.UnixNano(), State: m.State,
	})
}

// InsertDelivery records one delivery report.
func InsertDelivery(q DBTX, id, state, detail string, at int64) error {
	return New(q).InsertDelivery(stmtCtx, InsertDeliveryParams{MessageID: id, State: state, Detail: detail, At: at})
}

// InsertExpiredDeliveryNote records that a held message expired without a
// release, once per message.
func InsertExpiredDeliveryNote(q DBTX, id, detail string, at int64) error {
	return New(q).InsertExpiredDeliveryNote(stmtCtx, InsertExpiredDeliveryNoteParams{
		State: protocol.StateExpired, Detail: detail, At: at, ID: id,
		State_2: protocol.StateHeldBySession, State_3: protocol.StateExpired,
	})
}

// UpsertRetry schedules the next retry of a failed message.
func UpsertRetry(q DBTX, id string, attempts int, nextAt int64) error {
	return New(q).UpsertRetry(stmtCtx, UpsertRetryParams{MessageID: id, Attempts: int64(attempts), NextAt: nextAt})
}

// CountConversationMessages counts the messages of one conversation.
func CountConversationMessages(q DBTX, conversationID string) (int, error) {
	n, err := New(q).CountConversationMessages(stmtCtx, conversationID)
	return int(n), err
}

// MessageRecipient returns the recipient of a message, or "".
func MessageRecipient(q DBTX, id string) (string, error) {
	return New(q).MessageRecipient(stmtCtx, id)
}

// MessageLogFields returns what a log line names of a message.
func MessageLogFields(q DBTX, id string) (conversation, to, typ string, err error) {
	row, err := New(q).MessageLogFields(stmtCtx, id)
	return row.ConversationID, row.Recipient, row.Type, err
}

// MessageHoldKind returns the rate-window hold kind of a held message.
func MessageHoldKind(q DBTX, id string) (string, error) {
	return New(q).MessageHoldKind(stmtCtx, id)
}

// ConversationRoot returns the first message of a conversation.
func ConversationRoot(q DBTX, conversationID string) (sender string, senderCTO bool, err error) {
	row, err := New(q).ConversationRoot(stmtCtx, conversationID)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	return row.Sender, row.SenderCto != 0, err
}

// LatestTaskForIdle returns the newest task message a worker was sent.
func LatestTaskForIdle(q DBTX, owner, worker, typ string) (string, error) {
	return New(q).LatestTaskForIdle(stmtCtx, LatestTaskForIdleParams{Sender: owner, Recipient: worker, Type: typ})
}

// MaxHopBetween returns the greatest hop of a conversation between two
// sessions, and whether it has any.
func MaxHopBetween(q DBTX, conversationID, sender, recipient string) (int64, bool, error) {
	v, err := New(q).MaxHopBetween(stmtCtx, MaxHopBetweenParams{ConversationID: conversationID, Sender: sender, Recipient: recipient})
	if err != nil {
		return 0, false, err
	}
	switch n := v.(type) {
	case int64:
		return n, true, nil
	case nil:
		return 0, false, nil
	default:
		return 0, false, nil
	}
}

// CountSessionMessages counts the messages a session sent or received, leaving
// out agent-net's own notices.
func CountSessionMessages(q DBTX, id string) (int, error) {
	n, err := New(q).CountSessionMessages(stmtCtx, CountSessionMessagesParams{Sender: id, Recipient: id})
	return int(n), err
}

// CountChecksSent counts the idle check notices agent-net stored.
func CountChecksSent(q DBTX) (int, error) {
	n, err := New(q).CountChecksSent(stmtCtx)
	return int(n), err
}

// LoopMessageIDs lists the messages a session received since a time.
func LoopMessageIDs(q DBTX, recipient string, since int64) ([]string, error) {
	return New(q).LoopMessageIDs(stmtCtx, LoopMessageIDsParams{Recipient: recipient, CreatedAt: since})
}

// LoopStepIDs lists the step notices a session received since a time.
func LoopStepIDs(q DBTX, recipient string, since int64) ([]string, error) {
	return New(q).LoopStepIDs(stmtCtx, LoopStepIDsParams{Recipient: recipient, CreatedAt: since})
}

// NoticeByKey returns the id of the notice a sender stored under a key.
func NoticeByKey(q DBTX, sender, key string) (string, error) {
	return New(q).NoticeByKey(stmtCtx, NoticeByKeyParams{Sender: sender, IdemKey: key})
}

// CountStoredPair says whether both messages are stored and in no batch.
func CountStoredPair(q DBTX, first, second string) (bool, error) {
	return New(q).CountStoredPair(stmtCtx, CountStoredPairParams{ID: first, ID_2: second})
}

// RetryAttempts returns how many times a message was retried.
func RetryAttempts(q DBTX, id string) (int, error) {
	n, err := New(q).RetryAttempts(stmtCtx, id)
	return int(n), err
}

// DueRetries lists the messages whose retry is due.
func DueRetries(q DBTX, now int64) ([]string, error) {
	return New(q).DueRetries(stmtCtx, now)
}

// LastFailedDeliveryDetail returns the newest failure a message reported.
func LastFailedDeliveryDetail(q DBTX, id string) (string, error) {
	return New(q).LastFailedDeliveryDetail(stmtCtx, id)
}

// MarkDispatched moves a stored message to dispatched. It reports how many
// rows changed.
func MarkDispatched(q DBTX, id string) (int64, error) {
	res, err := New(q).MarkDispatched(stmtCtx, id)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// UnmarkDispatched moves a dispatched message back to stored.
func UnmarkDispatched(q DBTX, id string) error {
	return New(q).UnmarkDispatched(stmtCtx, id)
}

// MarkDeliveredToRecipient marks a stored message delivered to its recipient,
// as a bot session reading it does.
func MarkDeliveredToRecipient(q DBTX, id, recipient string) error {
	return New(q).MarkDeliveredToRecipient(stmtCtx, MarkDeliveredToRecipientParams{ID: id, Recipient: recipient})
}

// ClaimRetry takes a due failed message for one sender. It reports how many
// rows changed.
func ClaimRetry(q DBTX, id string, now int64) (int64, error) {
	res, err := New(q).ClaimRetry(stmtCtx, ClaimRetryParams{ID: id, ExpiresAt: now, NextAt: now})
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// FailClaimedRetry puts a claimed retry back to failed when the write fails.
func FailClaimedRetry(q DBTX, id string) error {
	return New(q).FailClaimedRetry(stmtCtx, id)
}

// HoldForBusy keeps a stored message at the gateway. It reports how many rows
// changed.
func HoldForBusy(q DBTX, id string, at int64) (int64, error) {
	res, err := New(q).HoldForBusy(stmtCtx, HoldForBusyParams{HeldAt: at, ID: id})
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ClaimHeldUrgent takes a message out of the busy hold. It reports how many
// rows changed, so one caller wins.
func ClaimHeldUrgent(q DBTX, id string) (int64, error) {
	res, err := New(q).ClaimHeldUrgent(stmtCtx, id)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ReleaseHeld drops the busy hold of one message.
func ReleaseHeld(q DBTX, id string) error {
	return New(q).ReleaseHeld(stmtCtx, id)
}

// ApplyDeliveryState moves a stored or dispatched message to a reported state.
// It reports how many rows changed.
func ApplyDeliveryState(q DBTX, state, id string) (int64, error) {
	res, err := New(q).ApplyDeliveryState(stmtCtx, ApplyDeliveryStateParams{State: state, ID: id})
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ReleaseHeldDelivery moves a message out of the session's hold. It reports
// how many rows changed.
func ReleaseHeldDelivery(q DBTX, state, id, from string) (int64, error) {
	res, err := New(q).ReleaseHeldDelivery(stmtCtx, ReleaseHeldDeliveryParams{State: state, ID: id, State_2: from})
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ExpireMessage expires one overdue message. It reports how many rows changed.
func ExpireMessage(q DBTX, id string, now int64) (int64, error) {
	res, err := New(q).ExpireMessage(stmtCtx, ExpireMessageParams{ID: id, ExpiresAt: now})
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteRetry drops the retry of a message.
func DeleteRetry(q DBTX, id string) error {
	return New(q).DeleteRetry(stmtCtx, id)
}

// DeleteRetryIfState drops the retry of a message only while the message has
// the state the caller expects.
func DeleteRetryIfState(q DBTX, id, state string) error {
	return New(q).DeleteRetryIfState(stmtCtx, DeleteRetryIfStateParams{MessageID: id, ID: id, State: state})
}

// UpdateParentState moves a replied or acknowledged request's children.
func UpdateParentState(q DBTX, state, id string) error {
	return New(q).UpdateParentState(stmtCtx, UpdateParentStateParams{
		State: state, ID: id,
		State_2: protocol.StateStored, State_3: protocol.StateDispatched,
		State_4: protocol.StateDelivered, State_5: protocol.StateHeldBySession,
	})
}

// ThreadReplyState answers every open request of a thread from its recipient.
func ThreadReplyState(q DBTX, conversationID, sender, recipient string) error {
	return New(q).ThreadReplyState(stmtCtx, ThreadReplyStateParams{
		State: protocol.StateReplied, ConversationID: conversationID, Sender: sender, Recipient: recipient,
		Type:    protocol.TypeRequest,
		State_2: protocol.StateStored, State_3: protocol.StateDispatched,
		State_4: protocol.StateDelivered, State_5: protocol.StateHeldBySession,
	})
}

// DeleteThreadRetries drops the retries of the requests a thread reply
// answered.
func DeleteThreadRetries(q DBTX, conversationID, sender, recipient string) error {
	return New(q).DeleteThreadRetries(stmtCtx, DeleteThreadRetriesParams{
		ConversationID: conversationID, Sender: sender, Recipient: recipient,
		Type: protocol.TypeRequest, State: protocol.StateReplied,
	})
}

// UpdateCombinedNotice stores the combined body and batch of a notice.
func UpdateCombinedNotice(q DBTX, id, body, batchJSON string) error {
	return New(q).UpdateCombinedNotice(stmtCtx, UpdateCombinedNoticeParams{Body: body, BatchJson: batchJSON, ID: id})
}

// MarkStepDispatched attaches a step to its notice carrier and dispatches it.
func MarkStepDispatched(q DBTX, stepID, carrierID string) error {
	return New(q).MarkStepDispatched(stmtCtx, MarkStepDispatchedParams{BatchID: carrierID, ID: stepID})
}

// UpdateCarrierBatch rewrites the text and flags of a batch carrier.
func UpdateCarrierBatch(q DBTX, id, batchJSON, body, typ string, urgent bool, expiresAt int64, approvalNote string) error {
	return New(q).UpdateCarrierBatch(stmtCtx, UpdateCarrierBatchParams{
		BatchJson: batchJSON, Body: body, Type: typ, Urgent: int64Bool(urgent),
		ExpiresAt: expiresAt, ApprovalNote: approvalNote, ID: id,
	})
}

// WithdrawCarrier withdraws a batch carrier and drops its batch.
func WithdrawCarrier(q DBTX, id string, at int64) error {
	return New(q).WithdrawCarrier(stmtCtx, WithdrawCarrierParams{State: protocol.StateWithdrawn, WithdrawnAt: at, ID: id})
}

// BatchCarrier says whether a message carries a batch.
func BatchCarrier(q DBTX, id string) (bool, error) {
	return New(q).BatchCarrier(stmtCtx, id)
}
