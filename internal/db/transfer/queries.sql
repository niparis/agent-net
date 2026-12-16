-- The fixed-shape statements of the transfers table, read and written by
-- internal/transfer:
-- name: TransferByID :one
SELECT id, sender, receiver, name, size, sha256, part_size, parts, created_at, expires_at, finished_at FROM transfers WHERE id = ?;

-- name: SenderStagedBytes :one
SELECT CAST(COALESCE(SUM(size), 0) AS INTEGER) FROM transfers WHERE sender = ?;

-- name: InsertTransfer :exec
INSERT INTO transfers
	(id, sender, receiver, name, size, sha256, part_size, parts, created_at, expires_at, finished_at)
	VALUES (?,?,?,?,?,?,?,?,?,?,0);

-- name: TransferPartsReceived :one
SELECT parts_received FROM transfers WHERE id = ?;

-- name: SetTransferPartsReceived :exec
UPDATE transfers SET parts_received = ? WHERE id = ?;

-- name: SetTransferFinished :exec
UPDATE transfers SET finished_at = ? WHERE id = ?;

-- name: DeleteTransfer :exec
DELETE FROM transfers WHERE id = ?;

-- name: ExpiredTransfers :many
SELECT id, sender, receiver, name, size, sha256, part_size, parts, created_at, expires_at, finished_at FROM transfers WHERE expires_at <= ? ORDER BY expires_at;

-- name: FindTransfers :many
SELECT id, sender, receiver, name, size, sha256, part_size, parts, created_at, expires_at, finished_at FROM transfers
	WHERE receiver = ? AND finished_at <> 0 AND name IN (sqlc.slice(names)) ORDER BY created_at;

-- The receiver of an upload must be an enrolled machine. nodes has no domain
-- package yet, so this read lives here.
-- name: EnrolledNodeCount :one
SELECT COUNT(*) FROM nodes WHERE id = ? AND removed = 0 AND state = 'enrolled';
