-- name: InsertFriction :exec
INSERT INTO friction(project,session,change_id,harness,model,area,text,created_at)
 VALUES(?,?,?,?,?,?,?,?);

-- name: UpdateFrictionStatus :exec
UPDATE friction SET status=?,status_by=?,status_at=?,status_link=?,status_note=? WHERE id=?;

-- name: FrictionIDsIn :many
SELECT f.id FROM friction f WHERE f.id IN (sqlc.slice(ids)) ORDER BY f.id;
