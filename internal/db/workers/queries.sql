-- name: StoredPrices :many
SELECT id,prompt,completion,cache_read,cache_write,updated_at FROM model_prices;

-- name: DeletePrices :exec
DELETE FROM model_prices;

-- name: UpsertPrice :exec
INSERT OR REPLACE INTO model_prices(id,prompt,completion,cache_read,cache_write,updated_at) VALUES(?,?,?,?,?,?);

-- name: SessionUsageJSON :one
SELECT json_extract(w,'$.usage') FROM (SELECT CASE WHEN json_valid(worker) THEN worker ELSE '{}' END AS w FROM sessions WHERE id=?)
WHERE json_type(w,'$.usage')='object';

-- name: WorkerUsageAll :many
SELECT session_id, MAX(usage_in), MAX(usage_out), MAX(usage_reasoning), MAX(usage_cache_read), MAX(usage_cache_write)
FROM worker_runs WHERE session_id<>'' GROUP BY session_id;

-- name: WorkerUsageIn :many
SELECT session_id, MAX(usage_in), MAX(usage_out), MAX(usage_reasoning), MAX(usage_cache_read), MAX(usage_cache_write)
FROM worker_runs WHERE session_id<>'' AND session_id IN (sqlc.slice(ids)) GROUP BY session_id;

-- name: NoticeBodiesForWorker :many
SELECT body FROM messages
WHERE body LIKE '[agent-net worker notice]%' AND body LIKE ?;

-- name: InsertPickQuota :exec
INSERT OR IGNORE INTO pick_quota(run_id, read) VALUES (?, ?);

-- name: OpenPickQuotaRunID :one
SELECT pq.run_id FROM pick_quota pq JOIN worker_assessments wa ON wa.run_id=pq.run_id
WHERE wa.session_id=? AND pq.run_end='' ORDER BY wa.started_at DESC LIMIT 1;

-- name: LatestRunUsage :one
SELECT usage_in, usage_out, usage_reasoning, usage_cache_read, usage_cache_write FROM worker_runs
WHERE session_id=? ORDER BY id DESC LIMIT 1;

-- name: SetPickQuotaRunEnd :exec
UPDATE pick_quota SET run_end=? WHERE run_id=? AND run_end='';

-- name: PickQuotaViews :many
SELECT wa.session_id, pq.run_id, pq.read, pq.run_end FROM pick_quota pq
JOIN worker_assessments wa ON wa.run_id=pq.run_id
WHERE wa.session_id IN (sqlc.slice(sessions)) ORDER BY wa.session_id, wa.started_at DESC;

-- name: PickCandidateQuotaRows :many
SELECT pos, name, pace_room, pace_factor, skipped_reason, left_out_reason
FROM pick_candidates WHERE run_id=? ORDER BY pos;

-- name: InsertAssessment :execresult
INSERT OR IGNORE INTO worker_assessments
 (run_id,session_id,started_at,assessed_at,reasoning,scope,coupling,uncertainty,verification,risk,d,label,bottleneck,confidence,rules_version,judge_harness,judge_model,reasons,picker_label,picker_note,error)
 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?);

-- name: SetAssessmentNote :exec
UPDATE worker_assessments SET picker_note=? WHERE run_id=?;

-- name: LatestAssessment :one
SELECT run_id,session_id,started_at,assessed_at,reasoning,scope,coupling,uncertainty,verification,risk,d,label,bottleneck,confidence,rules_version,judge_harness,judge_model,reasons,picker_label,picker_note,error
FROM worker_assessments WHERE session_id=? ORDER BY started_at DESC,rowid DESC LIMIT 1;

-- name: StopWorkerSession :exec
UPDATE sessions SET online=0, status='ended', worker_run_active=0, last_seen=?,
 worker_stopped_at=CASE WHEN worker_stopped_at=0 THEN ? ELSE worker_stopped_at END, worker_stop_pending=?
 WHERE id=? AND node_id=? AND worker<>'';

-- name: WorkerStoppedAt :one
SELECT worker_stopped_at FROM sessions WHERE id=?;

-- name: PendingWorkerStops :many
SELECT id, CASE WHEN json_valid(worker) THEN COALESCE(json_extract(worker,'$.owner'),'') ELSE '' END
FROM sessions WHERE node_id=? AND worker_stop_pending=1 ORDER BY worker_stopped_at, id;

-- name: ClearWorkerStopPending :exec
UPDATE sessions SET worker_stop_pending=0 WHERE id=? AND node_id=?;

-- name: CountAutoDefectsByChange :one
SELECT COUNT(*) FROM worker_defects WHERE auto_change_id=?;

-- name: CountAutoDefectsByChangeKindRevision :one
SELECT COUNT(*) FROM worker_defects WHERE auto_change_id=? AND auto_kind=? AND auto_revision=?;

-- name: CountManualDefectsSince :one
SELECT COUNT(*) FROM worker_defects WHERE session_id=? AND at>=? AND blame='worker'
 AND auto_change_id IS NULL;

-- name: InsertAutoDefect :exec
INSERT INTO worker_defects
 (run_id, session_id, caller, rater_model, severity, note, at, cause, escape_phase,
  auto_change_id, auto_kind, auto_revision)
 VALUES (?,?,?,?,?,?,?,?,?,?,?,?);

-- name: SetRunCause :exec
UPDATE worker_runs SET cause=? WHERE id=(
 SELECT id FROM worker_runs AS latest WHERE latest.session_id=? ORDER BY latest.id DESC LIMIT 1)
 AND (cause='' OR cause='unknown');

-- name: LatestCauses :many
SELECT lc.session_id, lc.cause FROM (
 SELECT session_id, cause, ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY id DESC) AS rn
 FROM worker_runs WHERE session_id IN (sqlc.slice(sessions))) AS lc WHERE lc.rn=1;

-- name: GatewayStateValue :one
SELECT value FROM gateway_state WHERE key=?;

-- name: SetGatewayState :exec
INSERT INTO gateway_state(key,value,updated_at) VALUES(?,?,?)
 ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at;

-- name: OwnerSettingValue :one
SELECT value FROM setting_values WHERE key=? AND level='network' AND scope='network' AND item='';

-- name: WeeklyRuns :many
SELECT r.ended_at, r.early_quit, r.fix_count, COALESCE(r.cause,''),
 COALESCE(CAST(json_extract(CASE WHEN json_valid(s.worker) THEN s.worker ELSE '{}' END, '$.tokens') AS INTEGER), 0)
FROM worker_runs r LEFT JOIN sessions s ON s.id = r.session_id
WHERE r.ended_at >= ? AND r.ended_at < ?;

-- name: WeeklyBriefDefectTimes :many
SELECT at FROM worker_defects WHERE blame = 'brief' AND at >= ? AND at < ?;

-- name: WeeklyWorkerDefectTimes :many
SELECT at FROM worker_defects WHERE blame = 'worker' AND at >= ? AND at < ?;

-- name: WeeklyEscapePhases :many
SELECT at, COALESCE(escape_phase,'') FROM worker_defects WHERE blame = 'worker' AND at >= ? AND at < ?;

-- name: SessionHarness :one
SELECT harness FROM sessions WHERE id=?;

-- name: InsertNoticeIgnore :execresult
INSERT OR IGNORE INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
 VALUES(?,?,?,?,?,?,?,0,?,?,?,?);

-- name: WorkerRunsVersion :one
SELECT COALESCE((SELECT CAST(value AS INTEGER) FROM gateway_state WHERE key='worker_runs_version'), 0);

-- name: WorkerRuns :many
SELECT node_id,session_id,task_id,model,harness,outcome,ended_at,run_seconds,continue_count,fix_count,auto_continue_count,early_quit
FROM worker_runs ORDER BY ended_at,id;

-- name: BurnRuns :many
SELECT r.id, r.session_id, r.harness, r.model, r.started_at, r.ended_at,
 COALESCE(CAST(json_extract(CASE WHEN json_valid(s.worker) THEN s.worker ELSE '{}' END, '$.tokens') AS INTEGER), 0)
FROM worker_runs r LEFT JOIN sessions s ON s.id = r.session_id
WHERE r.ended_at >= ? ORDER BY r.ended_at, r.id;

-- name: QuotaBudgets :many
SELECT window_seconds, budget_tokens FROM quota_blocks
WHERE node_id = '' AND provider = ? AND budget_tokens > 0;

-- name: LearnQuotaBudget :exec
INSERT INTO quota_blocks (node_id, provider, window_id, resets_at, at, window_seconds, budget_tokens) VALUES ('', ?, ?, 0, ?, ?, ?)
 ON CONFLICT (node_id, provider, window_id) DO UPDATE SET budget_tokens = excluded.budget_tokens, at = excluded.at;

-- name: OnlineWorkerSessions :many
SELECT id, node_id, harness, model, worker FROM sessions
WHERE archived_at=0 AND online=1 AND worker<>'' AND harness NOT IN ('bot','owner');

-- name: OnlineWorkerCountSessions :many
SELECT s.node_id, s.harness, s.model, s.worker
FROM sessions s LEFT JOIN nodes n ON n.id = s.node_id
WHERE s.archived_at=0 AND n.id IS NOT NULL AND s.online=1 AND s.worker<>'' AND s.harness NOT IN ('bot','owner');

-- name: JudgedSessions :many
SELECT session_id, d FROM worker_assessments WHERE d > 0 ORDER BY started_at, assessed_at;

-- name: DefectTotals :many
SELECT session_id, COUNT(*), COALESCE(SUM(severity), 0) FROM worker_defects
WHERE blame = 'worker' AND auto_kind IS NOT 'test' GROUP BY session_id;

-- name: SessionWorkerJSON :one
SELECT worker FROM sessions WHERE id = ?;

-- name: WorkerRunGeneration :one
SELECT worker_run_generation FROM sessions WHERE id=? AND node_id=?;

-- name: ProfileSuccessNodes :many
SELECT DISTINCT node_id FROM worker_runs WHERE harness = ? AND model IN (?, ?) AND outcome <> ?;

-- name: StartRequest :one
SELECT request, session_id FROM worker_starts WHERE ref=?;

-- name: ProviderLimitSessions :many
SELECT harness, model, limited_until, limited_reason FROM sessions
WHERE limited_until > ? AND archived_at = 0;

-- name: WorkerBriefBody :one
SELECT body FROM messages WHERE recipient=? AND COALESCE(worker_task,0)=1
ORDER BY created_at DESC, rowid DESC LIMIT 1;
