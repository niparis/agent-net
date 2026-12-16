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

-- The gateway's start queue. A queued start keeps the request JSON the gateway
-- was given, so a replay goes through the same checks as a new start.

-- name: EnqueueQueuedStart :execresult
INSERT OR IGNORE INTO gateway_worker_queue(seq,id,caller,owner,request,created_at)
VALUES(NULLIF(sqlc.arg(seq),0),sqlc.arg(id),sqlc.arg(caller),sqlc.arg(owner),sqlc.arg(request),sqlc.arg(created_at));

-- name: QueuedStartPosition :one
SELECT COUNT(*) FROM gateway_worker_queue WHERE seq<=(SELECT q.seq FROM gateway_worker_queue q WHERE q.id=sqlc.arg(id));

-- name: NextQueuedStart :one
SELECT id, caller, owner, request, created_at, seq FROM gateway_worker_queue
WHERE seq>sqlc.arg(after) ORDER BY seq LIMIT 1;

-- name: QueueOwner :one
SELECT owner FROM gateway_worker_queue WHERE id=sqlc.arg(id);

-- name: DropQueuedStartsAfter :execresult
DELETE FROM gateway_worker_queue
WHERE CASE WHEN json_valid(request) THEN json_extract(request,'$.after') END=sqlc.arg(session);

-- name: CountQueuedResume :one
SELECT COUNT(*) FROM gateway_worker_queue
WHERE CASE WHEN json_valid(request) THEN json_extract(request,'$.after')=sqlc.arg(session) AND json_extract(request,'$.resume') END;

-- name: QueuedStarts :many
SELECT id, owner, request, created_at FROM gateway_worker_queue ORDER BY seq;

-- name: QueuedStartCount :one
SELECT COUNT(*) FROM gateway_worker_queue;

-- name: DeleteQueuedStart :execresult
DELETE FROM gateway_worker_queue WHERE id=sqlc.arg(id);

-- name: QueuedRequestsBefore :many
SELECT request FROM gateway_worker_queue WHERE seq<sqlc.arg(before) ORDER BY seq;

-- name: SessionOnlineState :one
SELECT online, last_seen, harness FROM sessions WHERE id=sqlc.arg(id);

-- The facts a defect report is charged with. The latest run gives the run ID,
-- harness and model; the first run that has a caller or difficulty gives those,
-- because a follow-up run carries neither.

-- name: LatestRunFacts :one
SELECT id, harness, model FROM worker_runs WHERE session_id=sqlc.arg(session)
ORDER BY id DESC LIMIT 1;

-- name: FirstRunCaller :one
SELECT caller FROM worker_runs WHERE session_id=sqlc.arg(session) AND caller<>'' ORDER BY id LIMIT 1;

-- name: FirstRunDifficulty :one
SELECT difficulty FROM worker_runs WHERE session_id=sqlc.arg(session) AND difficulty<>'' ORDER BY id LIMIT 1;

-- name: SessionHarnessModelWorker :one
SELECT harness, model, worker FROM sessions WHERE id=sqlc.arg(id);

-- name: SessionModel :one
SELECT model FROM sessions WHERE id=sqlc.arg(id);

-- name: InsertWorkerDefect :execresult
INSERT INTO worker_defects (run_id, session_id, caller, rater_model, severity, note, at, cause, escape_phase)
VALUES (?,?,?,?,?,?,?,?,?);

-- name: InsertBriefDefect :execresult
INSERT INTO worker_defects (run_id, session_id, caller, rater_model, severity, note, at, blame)
VALUES (?,?,?,?,?,?,?,'brief');

-- The model track record.

-- name: WorkerTaskID :one
SELECT task_id FROM worker_runs WHERE session_id=sqlc.arg(session) AND task_id<>''
ORDER BY id DESC LIMIT 1;

-- name: InsertWorkerRun :exec
INSERT INTO worker_runs (node_id, session_id, harness, model, outcome, started_at, ended_at, run_seconds, continue_count, fix_count, auto_continue_count, caller, caller_session_id, difficulty, touches, difficulty_used, task_id, midrun_count, counters_known, files_changed, lines_changed, worker_complete, early_quit, caller_agent_id, cause, usage_in, usage_out, usage_reasoning, usage_cache_read, usage_cache_write, cost_usd, run_generation)
VALUES (sqlc.arg(node_id),sqlc.arg(session_id),sqlc.arg(harness),sqlc.arg(model),sqlc.arg(outcome),sqlc.arg(started_at),sqlc.arg(ended_at),sqlc.arg(run_seconds),sqlc.arg(continue_count),sqlc.arg(fix_count),sqlc.arg(auto_continue_count),sqlc.arg(caller),sqlc.arg(caller_session_id),sqlc.arg(difficulty),sqlc.arg(touches),sqlc.arg(difficulty_used),sqlc.arg(task_id),sqlc.arg(midrun_count),1, sqlc.arg(files_changed),sqlc.arg(lines_changed),sqlc.arg(worker_complete),sqlc.arg(early_quit), CASE WHEN EXISTS(SELECT 1 FROM worker_starts ws WHERE ws.session_id=sqlc.arg(agent_session) AND ws.owner=sqlc.arg(agent_owner)) THEN (SELECT ws.caller_agent_id FROM worker_starts ws WHERE ws.session_id=sqlc.arg(agent_session) AND ws.owner=sqlc.arg(agent_owner) ORDER BY ws.created_at DESC,ws.rowid DESC LIMIT 1) ELSE (SELECT se.agent_id FROM sessions se WHERE se.id=sqlc.arg(caller_session)) END, sqlc.arg(cause), sqlc.arg(usage_in),sqlc.arg(usage_out),sqlc.arg(usage_reasoning),sqlc.arg(usage_cache_read),sqlc.arg(usage_cache_write),sqlc.arg(cost_usd),sqlc.arg(run_generation));

-- name: ClearWorkerRunActive :exec
UPDATE sessions SET worker_run_active=0
WHERE id=sqlc.arg(id) AND node_id=sqlc.arg(node_id) AND worker<>''
 AND (sqlc.arg(generation)=0 OR worker_run_generation=sqlc.arg(generation));

-- name: SessionWorkerFacts :one
SELECT worker_started, harness, model FROM sessions WHERE id=sqlc.arg(id);

-- name: LatestRunModel :one
SELECT model FROM worker_runs WHERE session_id=sqlc.arg(session) AND model<>''
ORDER BY id DESC LIMIT 1;

-- name: FailedRunModels :many
SELECT DISTINCT model FROM worker_runs
WHERE node_id=sqlc.arg(node_id) AND harness=sqlc.arg(harness) AND outcome=sqlc.arg(outcome)
 AND ended_at>=sqlc.arg(since);

-- name: EarlyQuitLevels :many
SELECT harness, model, difficulty FROM worker_runs
WHERE node_id=sqlc.arg(node_id) AND early_quit=1 AND ended_at>=sqlc.arg(since);

-- The worker log's run rows and their caller names.

-- name: WorkerLogRows :many
SELECT r.session_id AS session_id, r.node_id AS node_id, COALESCE(n.hostname,'') AS hostname,
 COALESCE(NULLIF(s.repo_project,''),json_extract(CASE WHEN json_valid(s.worker) THEN s.worker ELSE '{}' END,'$.project'),'') AS project,
 r.harness AS harness, r.model AS model,
 COALESCE(NULLIF(s.worker_title,''),s.title,'') AS title,
 COALESCE(NULLIF(r.difficulty_used,''),r.difficulty) AS difficulty,
 r.outcome AS outcome, r.started_at AS started_at, r.run_seconds AS run_seconds, r.ended_at AS ended_at,
 COALESCE(NULLIF(r.caller_session_id,''),json_extract(CASE WHEN json_valid(s.worker) THEN s.worker ELSE '{}' END,'$.owner'),'') AS caller_session_id,
 r.usage_in AS usage_in, r.usage_out AS usage_out, r.usage_reasoning AS usage_reasoning,
 r.usage_cache_read AS usage_cache_read, r.usage_cache_write AS usage_cache_write, r.cost_usd AS cost_usd
FROM worker_runs r LEFT JOIN sessions s ON s.id=r.session_id LEFT JOIN nodes n ON n.id=r.node_id
ORDER BY r.started_at DESC, r.id DESC LIMIT sqlc.arg(row_limit);

-- name: BriefDefectsByCallers :many
SELECT caller, COUNT(*) AS n FROM worker_defects
WHERE blame='brief' AND caller IN (sqlc.slice(callers)) GROUP BY caller;

-- name: WorkerCaller :one
SELECT s.harness AS harness,
 COALESCE(NULLIF(s.name,''), NULLIF(s.title,''), s.id) AS name,
 COALESCE(n.hostname,'') AS hostname
FROM sessions s LEFT JOIN nodes n ON n.id=s.node_id WHERE s.id=sqlc.arg(id);

-- The tracked starts of a worker.

-- name: PruneClosedStarts :exec
DELETE FROM worker_starts WHERE state <> 'open' AND closed_at > 0 AND closed_at < sqlc.arg(before);

-- name: InsertWorkerStart :exec
INSERT OR IGNORE INTO worker_starts(ref,node_id,owner,project,harness,permissions,created_at,caller_agent_id,done)
VALUES(sqlc.arg(ref),sqlc.arg(node_id),sqlc.arg(owner),sqlc.arg(project),sqlc.arg(harness),sqlc.arg(permissions),sqlc.arg(created_at),(SELECT agent_id FROM sessions WHERE id=sqlc.arg(owner)),sqlc.arg(done));

-- name: StartDone :one
SELECT done FROM worker_starts WHERE session_id=sqlc.arg(session_id)
ORDER BY created_at DESC LIMIT 1;

-- name: BindStartSession :exec
UPDATE worker_starts SET session_id=sqlc.arg(session_id)
WHERE ref=sqlc.arg(ref) AND node_id=sqlc.arg(node_id) AND session_id='';

-- name: MarkStartUnknown :exec
UPDATE worker_starts SET launch_state='unknown'
WHERE ref=sqlc.arg(ref) AND node_id=sqlc.arg(node_id) AND state='open';

-- name: StartState :one
SELECT node_id, owner, session_id, state FROM worker_starts WHERE ref=sqlc.arg(ref);

-- name: StartNodeOwner :one
SELECT node_id, owner FROM worker_starts WHERE ref=sqlc.arg(ref);

-- name: SetStartRequest :exec
UPDATE worker_starts SET request=sqlc.arg(request) WHERE ref=sqlc.arg(ref);

-- name: DeleteOpenStart :exec
DELETE FROM worker_starts WHERE ref=sqlc.arg(ref) AND node_id=sqlc.arg(node_id) AND state='open';

-- name: ClaimStart :execresult
UPDATE worker_starts SET state='starting'
WHERE ref=sqlc.arg(ref) AND node_id=sqlc.arg(node_id) AND state='open';

-- name: UnclaimStart :exec
UPDATE worker_starts SET state='open'
WHERE ref=sqlc.arg(ref) AND node_id=sqlc.arg(node_id) AND state='starting';

-- name: CloseStart :exec
UPDATE worker_starts SET state='closed', closed_at=sqlc.arg(closed_at),
 session_id=CASE WHEN session_id='' THEN sqlc.arg(session_id) ELSE session_id END
WHERE ref=sqlc.arg(ref) AND node_id=sqlc.arg(node_id) AND (state='open' OR state='starting');

-- name: AbandonStart :exec
UPDATE worker_starts SET state='not_started', closed_at=sqlc.arg(closed_at)
WHERE ref=sqlc.arg(ref) AND node_id=sqlc.arg(node_id) AND state='open';

-- name: StartRecord :one
SELECT ref, node_id, owner, project, harness, permissions, state
FROM worker_starts WHERE ref=sqlc.arg(ref) AND node_id=sqlc.arg(node_id);

-- name: DeclareStartNotStarted :exec
UPDATE worker_starts SET state='not_started', closed_at=sqlc.arg(closed_at), reason=sqlc.arg(reason)
WHERE ref=sqlc.arg(ref) AND state IN ('open', 'starting');

-- name: SetStartTitle :exec
UPDATE worker_starts SET title=sqlc.arg(title) WHERE ref=sqlc.arg(ref);

-- A start that failed before or without a machine has no row yet. A closed
-- start has a running worker, so it did not fail.
-- name: RecordFailedStart :exec
INSERT INTO worker_starts(ref,node_id,owner,project,harness,state,created_at,closed_at,caller_agent_id,title,reason)
VALUES(sqlc.arg(ref),sqlc.arg(node_id),sqlc.arg(owner),sqlc.arg(project),sqlc.arg(harness),'not_started',sqlc.arg(at),sqlc.arg(at),(SELECT agent_id FROM sessions WHERE id=sqlc.arg(owner)),sqlc.arg(title),sqlc.arg(reason))
ON CONFLICT(ref) DO UPDATE SET state='not_started', closed_at=excluded.closed_at, reason=excluded.reason,
 title=CASE WHEN excluded.title='' THEN worker_starts.title ELSE excluded.title END
WHERE worker_starts.state<>'closed';

-- A start whose launch named a session and has not ended: its worktree is
-- being checked out, or its task is on the way. Two starts that name one
-- session are listed once, the newer one.
-- name: StartingStarts :many
SELECT ref, owner, session_id, project, harness, title, created_at FROM (
 SELECT ref, owner, session_id, project, harness, title, created_at,
  ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY created_at DESC, rowid DESC) AS rn
 FROM worker_starts WHERE state IN ('open', 'starting') AND session_id<>'')
WHERE rn=1 ORDER BY created_at, ref;

-- A start whose worker ended after the start was made. If the task had reached
-- the gateway, the start would be closed, so this start never finished. A run
-- that ended before the start was made, such as the run a continue follows, does
-- not count. worker_runs keeps seconds and worker_starts keeps nanoseconds.
-- name: EndStartsOfEndedWorkers :execrows
UPDATE worker_starts SET state='not_started', closed_at=sqlc.arg(closed_at), reason=sqlc.arg(reason)
WHERE worker_starts.state IN ('open', 'starting') AND worker_starts.session_id<>'' AND EXISTS(
 SELECT 1 FROM worker_runs r WHERE r.session_id=worker_starts.session_id AND r.ended_at*1000000000>=worker_starts.created_at);

-- An open start older than the limit whose bound session is not online: its
-- machine is gone, and no live worker waits on it. A start with no session yet
-- may be queued by an older machine, so it is left alone. A starting start is
-- inside a relay call that ends within the relay wait, so only open starts are
-- taken.
-- name: EndStaleStarts :execrows
UPDATE worker_starts SET state='not_started', closed_at=sqlc.arg(closed_at), reason=sqlc.arg(reason)
WHERE worker_starts.state='open' AND worker_starts.session_id<>'' AND worker_starts.created_at<sqlc.arg(before) AND NOT EXISTS(
 SELECT 1 FROM sessions s WHERE s.id=worker_starts.session_id AND s.online=1);

-- name: FailedStarts :many
SELECT ref, owner, session_id, project, harness, title, reason, closed_at FROM worker_starts
WHERE state='not_started' AND reason<>'' ORDER BY closed_at, ref;

-- name: OpenStartCount :one
SELECT COUNT(*) FROM worker_starts WHERE state IN ('open', 'starting');

-- name: RecipientWorkerNode :one
SELECT node_id, CASE WHEN json_valid(worker) THEN COALESCE(json_extract(worker,'$.owner'),'') ELSE '' END AS owner
FROM sessions WHERE id=sqlc.arg(id) AND worker<>'';

-- name: CountStartBound :one
SELECT COUNT(*) FROM worker_starts
WHERE ref=sqlc.arg(ref) AND node_id=sqlc.arg(node_id) AND owner=sqlc.arg(owner) AND session_id=sqlc.arg(session_id);

-- name: UnknownStarts :many
SELECT ref, node_id FROM worker_starts
WHERE state='open' AND launch_state='unknown' AND created_at < sqlc.arg(before);

-- name: ResetStartingStarts :exec
UPDATE worker_starts SET state='open' WHERE state='starting';

-- What the workers of a machine said about its models and quota.

-- name: RecordModelFailure :exec
INSERT INTO model_failures (node_id, harness, model, at, auth_at) VALUES (?, ?, ?, ?, ?)
ON CONFLICT (node_id, harness, model) DO UPDATE SET at = excluded.at, auth_at = MAX(model_failures.auth_at, excluded.auth_at);

-- name: RecordModelAuthFailure :exec
INSERT INTO model_failures (node_id, harness, model, at, auth_at) VALUES (?, ?, ?, 0, ?)
ON CONFLICT (node_id, harness, model) DO UPDATE SET auth_at = MAX(model_failures.auth_at, excluded.auth_at);

-- name: RecordModelSuccess :exec
INSERT INTO model_failures (node_id, harness, model, at, success_at) VALUES (?, ?, ?, 0, ?)
ON CONFLICT (node_id, harness, model) DO UPDATE SET success_at = excluded.success_at;

-- name: FailedModelTimes :many
SELECT model, at FROM model_failures WHERE node_id = ? AND harness = ? AND at >= ?;

-- name: SucceededModelTimes :many
SELECT model, success_at FROM model_failures WHERE node_id = ? AND harness = ? AND success_at > 0 AND success_at >= ?;

-- name: ModelAuthRows :many
SELECT model, auth_at, success_at FROM model_failures WHERE node_id=? AND harness=? AND (auth_at>0 OR success_at>0);

-- name: RecordQuotaBlock :exec
INSERT INTO quota_blocks (node_id, provider, window_id, window_label, resets_at, detail, at) VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (node_id, provider, window_id) DO UPDATE SET window_label = excluded.window_label, resets_at = excluded.resets_at,
detail = excluded.detail, at = excluded.at;

-- name: NodeQuotaBlocks :many
SELECT provider, window_id, window_label, resets_at, at FROM quota_blocks WHERE node_id = ? AND resets_at > ?;

-- name: DeleteRunsEndedBefore :execrows
DELETE FROM worker_runs WHERE ended_at < ?;

-- name: CallerHandbackSessions :many
SELECT session_id FROM worker_runs WHERE ended_at>=? AND caller_session_id=? ORDER BY ended_at;

-- name: BindOwnerStartSession :exec
UPDATE worker_starts SET session_id=sqlc.arg(session_id)
WHERE ref=sqlc.arg(ref) AND node_id=sqlc.arg(node_id) AND owner=sqlc.arg(owner) AND session_id='';

-- name: MoveWorkerRunCaller :exec
UPDATE worker_runs SET caller_session_id=sqlc.arg(new_session) WHERE caller_session_id=sqlc.arg(old_session);
