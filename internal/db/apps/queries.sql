-- The fixed-shape statements of the apps domain: the apps and app_tokens
-- tables, and the oauth_pending, oauth_codes and oauth_attempts tables of the
-- sign-in that makes them.
-- name: IssueFamilyToken :execresult
INSERT INTO app_tokens (hash, app_id, type, expires_at, created_at, family_id, purpose) SELECT ?, id, ?, ?, ?, ?, ? FROM apps WHERE id = ? AND revoked_at IS NULL AND state = 'approved';

-- name: TrimAccessTokens :exec
DELETE FROM app_tokens WHERE hash IN (SELECT t.hash FROM app_tokens t WHERE t.app_id=? AND t.type='access' ORDER BY t.created_at DESC, t.rowid DESC LIMIT -1 OFFSET 20);

-- name: AppForToken :one
SELECT id, name, kind, client_id, client_name, redirect_uris, created_at, last_used_at, revoked_at, grants FROM apps WHERE revoked_at IS NULL AND id = (SELECT app_id FROM app_tokens WHERE hash = ? AND type = ? AND purpose = ? AND expires_at > ? AND used_at IS NULL);

-- name: TouchAppUse :exec
UPDATE apps SET last_used_at = CAST(sqlc.arg(last_used_at) AS INTEGER) WHERE id = sqlc.arg(id);

-- name: RefreshTokenForApp :one
SELECT t.app_id,t.family_id,t.used_at,t.expires_at FROM app_tokens t JOIN apps a ON a.id=t.app_id WHERE t.hash=? AND t.type='refresh' AND a.revoked_at IS NULL;

-- name: DeleteFamilyUnusedTokens :exec
DELETE FROM app_tokens WHERE family_id=? AND used_at IS NULL;

-- name: FamilyRotationsSince :one
SELECT count(*) FROM app_tokens WHERE family_id=sqlc.arg(family_id) AND type='refresh' AND used_at>CAST(sqlc.arg(since) AS INTEGER);

-- name: MarkTokenUsed :exec
UPDATE app_tokens SET used_at=CAST(sqlc.arg(used_at) AS INTEGER) WHERE hash=sqlc.arg(hash);

-- name: TrimRefreshTokens :exec
DELETE FROM app_tokens WHERE hash IN (SELECT t.hash FROM app_tokens t WHERE t.app_id=? AND t.type='refresh' AND t.used_at IS NOT NULL ORDER BY t.used_at DESC, t.rowid DESC LIMIT -1 OFFSET 2000);

-- name: RevokeApp :execresult
UPDATE apps SET revoked_at = CAST(sqlc.arg(revoked_at) AS INTEGER) WHERE id = sqlc.arg(id) AND revoked_at IS NULL AND state = 'approved';

-- name: DeleteAppTokens :exec
DELETE FROM app_tokens WHERE app_id = ?;

-- name: RenameApp :execresult
UPDATE apps SET name=? WHERE id=? AND revoked_at IS NULL AND state='approved';

-- name: AppKindAndGrants :one
SELECT kind, grants FROM apps WHERE id=? AND revoked_at IS NULL AND state='approved';

-- name: SetAppGrants :exec
UPDATE apps SET grants=? WHERE id=?;

-- name: ApprovedApps :many
SELECT id, name, kind, client_id, client_name, redirect_uris, created_at, last_used_at, revoked_at, grants FROM apps WHERE state = 'approved' ORDER BY created_at, id;

-- name: DeleteExpiredTokens :exec
DELETE FROM app_tokens WHERE (used_at IS NULL AND expires_at <= CAST(sqlc.arg(now) AS INTEGER)) OR (used_at IS NOT NULL AND used_at <= CAST(sqlc.arg(used_before) AS INTEGER));

-- name: TrimRankedRefreshTokens :exec
DELETE FROM app_tokens WHERE rowid IN (SELECT rowid FROM (SELECT rowid, row_number() OVER (PARTITION BY app_id ORDER BY used_at DESC, rowid DESC) AS rn FROM app_tokens WHERE type='refresh' AND used_at IS NOT NULL) WHERE rn>2000);

-- name: BotApps :many
SELECT id,client_name,created_at,last_used_at,grants FROM apps WHERE kind='bot' AND revoked_at IS NULL ORDER BY created_at,id;

-- name: AppGrants :one
SELECT grants FROM apps WHERE id=? AND revoked_at IS NULL;

-- name: BotAppName :one
SELECT name FROM apps WHERE id=? AND kind='bot' AND revoked_at IS NULL;

-- name: ActiveAppCount :one
SELECT count(*) FROM apps WHERE id=? AND revoked_at IS NULL;

-- Registered OAuth clients: a row of apps that is not an app yet.

-- name: SweepRegisteredApps :exec
DELETE FROM apps WHERE state='registered' AND created_at<=?;

-- name: RegisteredAppCount :one
SELECT count(*) FROM apps WHERE state='registered';

-- name: DeletePendingOfOldestRegisteredApp :exec
DELETE FROM oauth_pending WHERE client_id=(SELECT client_id FROM apps WHERE id=(SELECT id FROM apps WHERE state='registered' ORDER BY created_at,rowid LIMIT 1));

-- name: DeleteOldestRegisteredApp :exec
DELETE FROM apps WHERE id=(SELECT id FROM apps WHERE state='registered' ORDER BY created_at,rowid LIMIT 1);

-- name: RegistrationAttemptsSince :one
SELECT count(*) FROM oauth_attempts WHERE kind='registration' AND source=? AND at>?;

-- name: InsertRegisteredApp :exec
INSERT INTO apps (id,name,kind,client_id,client_name,redirect_uris,created_at,grants,grant_types,response_types,token_endpoint_auth_method,source,state) VALUES (?,'','bot',?,?,?,?,'[]',?,?,?,?,'registered');

-- name: DeleteOutdatedRegistrationAttempts :exec
DELETE FROM oauth_attempts WHERE kind='registration' AND at<=?;

-- name: RecordRegistrationAttempt :exec
INSERT INTO oauth_attempts (kind,source,at) VALUES ('registration',?,?);

-- name: ClientByClientID :one
SELECT client_id,client_name,redirect_uris,grant_types,response_types,token_endpoint_auth_method,created_at FROM apps WHERE client_id=? LIMIT 1;

-- Pending sign-ins.

-- name: DeleteExpiredPending :exec
DELETE FROM oauth_pending WHERE expires_at<=?;

-- name: PendingUserCodeCount :one
SELECT count(*) FROM oauth_pending WHERE user_code=? AND expires_at > ?;

-- name: InsertPending :exec
INSERT INTO oauth_pending (id,user_code,client_id,redirect_uri,code_challenge,state,resource,created_at,expires_at,status,source) VALUES (?,?,?,?,?,?,?,?,?,?,?);

-- name: PendingOfClientCount :one
SELECT count(*) FROM oauth_pending WHERE status='pending' AND client_id=?;

-- name: PendingOfSourceCount :one
SELECT count(*) FROM oauth_pending WHERE status='pending' AND source=?;

-- name: PendingCount :one
SELECT count(*) FROM oauth_pending WHERE status='pending';

-- name: DeleteOldestPending :exec
DELETE FROM oauth_pending WHERE id=(SELECT id FROM oauth_pending WHERE status='pending' ORDER BY created_at,rowid LIMIT 1);

-- name: PendingByUserCode :one
SELECT p.id,p.user_code,p.client_id,c.client_name,p.redirect_uri,p.resource,p.created_at,p.expires_at FROM oauth_pending p LEFT JOIN apps c ON c.id=(SELECT id FROM apps WHERE client_id=p.client_id LIMIT 1) WHERE c.id IS NOT NULL AND p.user_code=? AND p.status='pending' AND p.expires_at>?;

-- name: DeleteOutdatedCodeMisses :exec
DELETE FROM oauth_attempts WHERE kind='code_miss' AND at <= ?;

-- name: CodeMissesSince :one
SELECT count(*) FROM oauth_attempts WHERE kind='code_miss' AND source=? AND at>?;

-- name: RecordCodeMiss :exec
INSERT INTO oauth_attempts (kind,source,at) VALUES ('code_miss',?,?);

-- name: PendingForApproval :one
SELECT p.client_id,c.client_name,p.redirect_uri FROM oauth_pending p LEFT JOIN apps c ON c.id=(SELECT id FROM apps WHERE client_id=p.client_id LIMIT 1) WHERE c.id IS NOT NULL AND p.id=? AND p.status='pending' AND p.expires_at>?;

-- name: InsertApprovedApp :exec
INSERT INTO apps (id,name,kind,client_id,client_name,redirect_uris,created_at,grant_types,response_types,token_endpoint_auth_method,source) SELECT ?,?,'bot',?,?,COALESCE(c.redirect_uris,'[]'),?,COALESCE(c.grant_types,'[]'),COALESCE(c.response_types,'[]'),COALESCE(c.token_endpoint_auth_method,'none'),COALESCE(c.source,'') FROM (SELECT 1) LEFT JOIN apps c ON c.client_id=? LIMIT 1;

-- name: DeleteRegisteredAppOfClient :exec
DELETE FROM apps WHERE client_id=? AND state='registered';

-- name: ApprovePending :exec
UPDATE oauth_pending SET status='approved', app_id=sqlc.arg(app_id), approved_at=CAST(sqlc.arg(approved_at) AS INTEGER) WHERE id=sqlc.arg(id);

-- name: RefusePending :execresult
UPDATE oauth_pending SET status='refused' WHERE id=? AND status='pending' AND expires_at>?;

-- name: PendingState :one
SELECT client_id,redirect_uri,code_challenge,state,status,app_id,expires_at FROM oauth_pending WHERE id=?;

-- name: SupersededCodeUsed :one
SELECT EXISTS(SELECT 1 FROM oauth_codes WHERE pending_id=? AND used_at IS NOT NULL);

-- name: LatestCodeOfPending :one
SELECT retry_code,expires_at,used_at FROM oauth_codes WHERE pending_id=? ORDER BY rowid DESC LIMIT 1;

-- name: InsertCode :exec
INSERT INTO oauth_codes (hash,pending_id,app_id,client_id,redirect_uri,code_challenge,expires_at,retry_code) VALUES (?,?,?,?,?,?,?,?);

-- name: CodeByHash :one
SELECT app_id,client_id,redirect_uri,code_challenge,expires_at,used_at,pending_id FROM oauth_codes WHERE hash=?;

-- name: ConsumeCode :exec
UPDATE oauth_codes SET used_at=CAST(sqlc.arg(used_at) AS INTEGER), retry_code='' WHERE hash=sqlc.arg(hash);

-- name: RefreshClientOfToken :one
SELECT a.client_id FROM app_tokens t JOIN apps a ON a.id=t.app_id WHERE t.hash=? AND t.type='refresh' AND (t.expires_at>? OR t.used_at IS NOT NULL) AND a.revoked_at IS NULL;

-- name: OldestCodeMiss :one
SELECT at FROM oauth_attempts WHERE kind='code_miss' AND source=? AND at>? ORDER BY at LIMIT 1;

-- name: ClearExpiredRetryCodes :exec
UPDATE oauth_codes SET retry_code='' WHERE expires_at<=? AND used_at IS NULL;

-- name: DeleteExpiredCodes :exec
DELETE FROM oauth_codes WHERE (oauth_codes.used_at IS NULL AND oauth_codes.expires_at<=CAST(sqlc.arg(expires_at) AS INTEGER) AND NOT EXISTS (SELECT 1 FROM oauth_pending WHERE oauth_pending.id=oauth_codes.pending_id)) OR (oauth_codes.used_at IS NOT NULL AND oauth_codes.used_at<=CAST(sqlc.arg(used_before) AS INTEGER));
