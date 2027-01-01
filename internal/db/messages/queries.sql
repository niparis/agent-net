-- The fixed-shape statements of the messages domain. A statement whose WHERE
-- clause, IN list or SELECT list is built at run time, and the statements the
-- plan test reads, are in dynamic.go.

-- name: InsertMessage :exec
INSERT INTO messages (id, conversation_id, parent_id, sender, recipient, type, body, hop,
	idem_key, created_at, expires_at, state, sender_cto, owner_approved, worker_task, is_order, urgent, hold_kind, hold_until, files, progress, progress_until, approval_note) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?);

-- name: InsertNotification :exec
INSERT INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
 VALUES(?,?,?,?,?,?,?,0,?,?,?,?);

-- name: InsertNotificationIgnore :execresult
INSERT OR IGNORE INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
 VALUES(?,?,?,?,?,?,?,0,?,?,?,?);

-- name: InsertAutomaticMessage :exec
INSERT INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state,worker_task)
 VALUES(?,?,?,?,?,?,?,0,?,?,?,?,?);

-- name: InsertBusyBatch :exec
INSERT INTO messages (id, conversation_id, parent_id, sender, recipient, type, body, hop,
	idem_key, created_at, expires_at, state, sender_cto, owner_approved, urgent, batch_json, approval_note)
 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?);

-- name: InsertHeldReply :exec
INSERT INTO messages (id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state,sender_cto)
 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,0);

-- name: InsertDelivery :exec
INSERT INTO deliveries (message_id, state, detail, at) VALUES (?,?,?,?);

-- name: InsertExpiredDeliveryNote :exec
INSERT INTO deliveries (message_id, state, detail, at)
	SELECT m.id, ?, ?, ? FROM messages m
	WHERE m.id = ? AND m.state = ?
		AND NOT EXISTS (SELECT 1 FROM deliveries d WHERE d.message_id = m.id AND d.state = ?);

-- name: UpsertRetry :exec
INSERT INTO delivery_retries(message_id,attempts,next_at) VALUES(?,?,?) ON CONFLICT(message_id) DO UPDATE SET attempts=excluded.attempts,next_at=excluded.next_at;

-- name: CountConversationMessages :one
SELECT COUNT(*) FROM messages WHERE conversation_id = ?;

-- name: MessageRecipient :one
SELECT recipient FROM messages WHERE id = ?;

-- name: MessageHoldKind :one
SELECT hold_kind FROM messages WHERE id=?;

-- name: MessageLogFields :one
SELECT conversation_id, recipient, type FROM messages WHERE id = ?;

-- name: ConversationRoot :one
SELECT sender,sender_cto FROM messages WHERE conversation_id=? AND parent_id='' ORDER BY rowid LIMIT 1;

-- name: LatestTaskForIdle :one
SELECT id FROM messages WHERE (sender=? OR (sender='agent-net' AND worker_task=1)) AND recipient=? AND type=? ORDER BY rowid DESC LIMIT 1;

-- name: MaxHopBetween :one
SELECT MAX(hop) FROM messages WHERE conversation_id=? AND sender=? AND recipient=?;

-- name: CountSessionMessages :one
SELECT COUNT(*) FROM messages WHERE (sender=? OR recipient=?) AND sender<>'agent-net';

-- name: CountChecksSent :one
SELECT COUNT(*) FROM messages WHERE sender='agent-net' AND idem_key GLOB 'check:*';

-- name: LoopMessageIDs :many
SELECT id FROM messages WHERE recipient=? AND created_at>=? AND sender<>'agent-net' ORDER BY created_at;

-- name: LoopStepIDs :many
SELECT id FROM messages INDEXED BY messages_recipient WHERE recipient=? AND created_at>=? AND sender='agent-net' AND idem_key GLOB 'step_*' ORDER BY created_at;

-- name: NoticeByKey :one
SELECT id FROM messages WHERE sender=? AND idem_key=?;

-- name: CountStoredPair :one
SELECT COUNT(*)=2 FROM messages WHERE id IN (?,?) AND state='stored' AND batch_id='';

-- name: RetryAttempts :one
SELECT attempts FROM delivery_retries WHERE message_id=?;

-- name: DueRetries :many
SELECT message_id FROM delivery_retries WHERE next_at <= ?;

-- name: LastFailedDeliveryDetail :one
SELECT detail FROM deliveries WHERE message_id=? AND state='failed' ORDER BY rowid DESC LIMIT 1;

-- name: MarkDispatched :execresult
UPDATE messages SET state = 'dispatched' WHERE id = ? AND state = 'stored';

-- name: UnmarkDispatched :exec
UPDATE messages SET state = 'stored' WHERE id = ? AND state = 'dispatched';

-- name: MarkDeliveredToRecipient :exec
UPDATE messages SET state='delivered' WHERE id=? AND recipient=? AND state='stored';

-- name: ClaimRetry :execresult
UPDATE messages SET state='dispatched' WHERE id=? AND state='failed' AND expires_at>? AND EXISTS (SELECT 1 FROM delivery_retries WHERE message_id=messages.id AND next_at<=?);

-- name: FailClaimedRetry :exec
UPDATE messages SET state='failed' WHERE id=? AND state='dispatched';

-- name: HoldForBusy :execresult
UPDATE messages SET held_for_busy=1, held_at=? WHERE id=? AND state='stored' AND held_for_busy=0;

-- name: ClaimHeldUrgent :execresult
UPDATE messages SET held_for_busy=0, held_at=0 WHERE id=? AND state='stored' AND held_for_busy=1;

-- name: ReleaseHeld :exec
UPDATE messages SET held_for_busy=0, held_at=0 WHERE id=?;

-- name: ApplyDeliveryState :execresult
UPDATE messages SET state = ? WHERE id = ? AND state IN ('stored','dispatched');

-- name: ReleaseHeldDelivery :execresult
UPDATE messages SET state=? WHERE id=? AND state=?;

-- name: ExpireMessage :execresult
UPDATE messages SET state='expired' WHERE id=? AND (state IN ('stored','dispatched','held','held_by_session') OR (state='failed' AND EXISTS (SELECT 1 FROM delivery_retries WHERE message_id=messages.id))) AND expires_at<=?;

-- name: DeleteRetry :exec
DELETE FROM delivery_retries WHERE message_id=?;

-- name: DeleteRetryIfState :exec
DELETE FROM delivery_retries WHERE message_id=? AND EXISTS (SELECT 1 FROM messages WHERE id=? AND state=?);

-- name: UpdateParentState :exec
UPDATE messages SET state = ? WHERE id = ? AND held_for_busy = 0 AND state IN (?,?,?,?);

-- name: ThreadReplyState :exec
UPDATE messages SET state = ? WHERE conversation_id = ? AND sender = ? AND recipient = ? AND (type = ? OR is_order = 1) AND held_for_busy = 0 AND state IN (?,?,?,?);

-- name: DeleteThreadRetries :exec
DELETE FROM delivery_retries WHERE message_id IN (SELECT id FROM messages WHERE conversation_id = ? AND sender = ? AND recipient = ? AND (type = ? OR is_order = 1) AND state = ?);

-- name: UpdateCombinedNotice :exec
UPDATE messages SET body=?,batch_json=? WHERE id=?;

-- name: MarkStepDispatched :exec
UPDATE messages SET batch_id=?,state='dispatched' WHERE id=?;

-- name: UpdateCarrierBatch :exec
UPDATE messages SET batch_json=?, body=?, type=?, urgent=?, expires_at=?, approval_note=? WHERE id=?;

-- name: WithdrawCarrier :exec
UPDATE messages SET state=?, withdrawn_at=?, batch_json='' WHERE id=?;

-- name: BatchCarrier :one
SELECT batch_json<>'' FROM messages WHERE id=?;

-- A session that is replaced hands its undelivered messages to the new session.
-- A message the old session has already been given stays where it is.

-- name: MoveUndeliveredRecipient :exec
UPDATE messages SET recipient=sqlc.arg(new_recipient)
WHERE recipient=sqlc.arg(old_recipient) AND state IN ('held','stored','dispatched','failed');

-- A wake keeps the queued messages of a session until the wake has had time to
-- register it. Only messages that are still undelivered and not yet expired move.

-- name: ExtendWakeExpiry :exec
UPDATE messages SET expires_at=MAX(expires_at,CAST(sqlc.arg(until) AS INTEGER))
WHERE recipient=sqlc.arg(recipient) AND state IN ('stored','dispatched','failed') AND expires_at>sqlc.arg(now);

-- name: StoredSenders :many
SELECT DISTINCT sender FROM messages WHERE recipient=sqlc.arg(recipient) AND state='stored' AND expires_at>sqlc.arg(now);

