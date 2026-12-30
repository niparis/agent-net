-- The fixed-shape statements of the sessions domain: the sessions and
-- agent_loops tables. A statement built at run time, and the statements with a
-- planner hint, are in dynamic.go.

-- Registration.

-- name: ReclaimWorkerNative :exec
UPDATE sessions SET native_id=sqlc.arg(native_id) WHERE sessions.id=sqlc.arg(id) AND sessions.node_id=sqlc.arg(node_id) AND sessions.harness=sqlc.arg(harness) AND sessions.online=0 AND CASE WHEN json_valid(sessions.worker) THEN json_extract(sessions.worker, '$.id') END=sqlc.arg(worker_id) AND sessions.native_id<>sqlc.arg(native_id) AND NOT EXISTS (SELECT 1 FROM sessions o WHERE o.node_id=sqlc.arg(node_id) AND o.harness=sqlc.arg(harness) AND o.native_id=sqlc.arg(native_id));

-- name: KnownSession :one
SELECT id, name, waiting, status, replaced_by, name_fixed, worker_stopped_at, online FROM sessions WHERE node_id=? AND harness=? AND native_id=?;

-- name: SessionClosedAt :one
SELECT closed_at FROM sessions WHERE id=?;

-- name: ReopenSession :exec
UPDATE sessions SET closed_at=0 WHERE id=?;

-- name: WorkerRunGeneration :one
SELECT worker_run_generation FROM sessions WHERE id=?;

-- name: StartWorkerGeneration :exec
UPDATE sessions SET worker_run_generation=?, worker_run_active=1 WHERE id=?;

-- name: KeepWorkerGeneration :exec
UPDATE sessions SET worker_run_generation=MAX(worker_run_generation,CAST(sqlc.arg(generation) AS INTEGER)) WHERE id=sqlc.arg(id);

-- name: CountSessionsWithID :one
SELECT COUNT(*) FROM sessions WHERE id=?;

-- name: SessionIDByNative :one
SELECT id FROM sessions WHERE node_id=? AND harness=? AND native_id=?;

-- name: SetSessionRepoAndAgent :exec
UPDATE sessions SET
	repo_id=CASE WHEN harness IN ('cto','owner') THEN NULL ELSE (SELECT id FROM repos WHERE id=COALESCE(NULLIF(repo_project,''),announced_project)) END,
	agent_id=CASE WHEN harness='cto' THEN 'cto' WHEN harness='owner' OR worker<>'' THEN NULL ELSE agent_id END
	WHERE sessions.id=?;

-- name: InheritReplacedAgent :exec
UPDATE sessions SET agent_id=(SELECT p.agent_id FROM sessions p
	WHERE p.node_id=? AND p.harness=? AND p.native_id=? AND p.id<>sessions.id AND p.worker='' AND p.replaced_by='' AND p.agent_id<>'')
	WHERE sessions.id=? AND agent_id IS NULL;

-- name: SessionRepoID :one
SELECT COALESCE(repo_id,'') FROM sessions WHERE id=?;

-- name: SetStartedBy :exec
UPDATE sessions SET started_by=? WHERE id=?;

-- name: SessionName :one
SELECT name FROM sessions WHERE id=?;

-- name: WakeRegisteredCTO :exec
UPDATE sessions SET online=1, archived_at=0, status=CASE WHEN online=0 THEN 'dormant' ELSE status END, last_seen=? WHERE node_id=? AND harness='cto' AND id=(SELECT value FROM gateway_state WHERE key='cto_session');

-- name: OnlineNonCTOSessions :many
SELECT id FROM sessions WHERE node_id = ? AND online = 1 AND harness <> 'cto';

-- Presence.

-- name: DropSession :exec
UPDATE sessions SET online = 0,
	status = CASE WHEN worker<>'' AND worker_run_active=0 THEN 'ended' ELSE status END,
	last_seen = ? WHERE id = ?;

-- name: SetSessionOffline :exec
UPDATE sessions SET online = 0, harness_lost=0,
	status = CASE WHEN worker<>'' AND worker_run_active=0 THEN 'ended' ELSE status END,
	last_seen = ? WHERE id = ? AND node_id = ?;

-- name: SetSessionLost :exec
UPDATE sessions SET online=0,harness_lost=CASE WHEN status='busy' AND worker='' THEN 1 ELSE 0 END,last_seen=? WHERE id=? AND node_id=?;

-- name: SetNodeSessionsOffline :exec
UPDATE sessions SET online = 0,
	status = CASE WHEN worker<>'' AND worker_run_active=0 THEN 'ended' ELSE status END,
	last_seen = ? WHERE node_id = ? AND online = 1;

-- name: DisconnectRemovedMachine :exec
UPDATE sessions SET online=0 WHERE node_id=?;

-- name: SetAllSessionsOffline :exec
UPDATE sessions SET online = 0;

-- name: ReopenOpenCodeSession :exec
UPDATE sessions SET closed_at=0 WHERE id=? AND node_id=? AND harness='opencode' AND worker='';

-- name: CloseOpenCodeSession :exec
UPDATE sessions SET closed_at=?, online=0, status='ended', harness_lost=0 WHERE id=? AND node_id=? AND harness='opencode' AND worker='';

-- Workers' session records.

-- name: SetWorkerSessionEnded :execresult
UPDATE sessions SET online = 0, status = 'ended', worker_run_active = 0,
	last_seen = sqlc.arg(last_seen) WHERE id = sqlc.arg(id) AND node_id = sqlc.arg(node_id) AND (CAST(sqlc.arg(generation) AS INTEGER)=0 OR worker_run_generation=CAST(sqlc.arg(generation) AS INTEGER));

-- name: SetWorkerRunActive :exec
UPDATE sessions SET worker_run_active = 1, worker_run_generation=MAX(worker_run_generation,CAST(sqlc.arg(generation) AS INTEGER)) WHERE id = sqlc.arg(id) AND node_id = sqlc.arg(node_id) AND worker<>'' AND worker_stopped_at=0 AND (CAST(sqlc.arg(generation) AS INTEGER)=0 OR worker_run_generation<=CAST(sqlc.arg(generation) AS INTEGER));

-- name: SessionWorkerRecord :one
SELECT worker FROM sessions WHERE id = ? AND node_id = ?;

-- name: SetSessionWorkerRecord :exec
UPDATE sessions SET worker = ? WHERE id = ? AND node_id = ?;

-- name: ReleaseRetainedWorkers :exec
UPDATE sessions SET worker_retained=0 WHERE node_id=? AND worker_retained<>0;

-- name: RetainWorker :exec
UPDATE sessions SET worker_retained=1 WHERE node_id=? AND id=? AND worker<>'';

-- name: CleanableWorkerSessions :many
SELECT id FROM sessions WHERE archived_at=0 AND pinned_at=0 AND node_id = ? AND online = 0 AND worker != ''
	AND (worker_started = 0 OR worker_started < ?);

-- name: DeleteSession :exec
DELETE FROM sessions WHERE id = ?;

-- name: GhostWorktreeSessions :many
SELECT id FROM sessions WHERE archived_at=0 AND pinned_at=0 AND owner_used_at < sqlc.arg(used_before) AND node_id = sqlc.arg(node_id) AND online = 0 AND worker = ''
	AND substr(cwd, 1, sqlc.arg(prefix_len)) = sqlc.arg(prefix);

-- name: DeleteAgedSessions :execresult
DELETE FROM sessions WHERE archived_at=0 AND pinned_at=0 AND owner_used_at < ? AND last_active < ? AND harness <> 'bot' AND worker_retained = 0 AND online = 0 AND last_seen < ?;

-- name: WorkerEndedOrOffline :one
SELECT EXISTS(SELECT 1 FROM sessions WHERE id=? AND worker<>'' AND (online=0 OR worker_run_active=0));

-- name: OwningWorkerCount :one
SELECT COUNT(*) FROM sessions WHERE online=1 AND worker<>''
	AND json_valid(worker) AND json_extract(worker,'$.owner')=?;

-- name: WorkerOwnedBy :one
SELECT EXISTS(SELECT 1 FROM sessions WHERE id=? AND json_valid(worker) AND json_extract(worker,'$.owner')=?);

-- name: SessionWorkerOwner :one
SELECT CAST(COALESCE(CASE WHEN json_valid(worker) THEN json_extract(worker, '$.owner') END, '') AS TEXT) FROM sessions WHERE id=?;

-- name: WorkerCallerAgent :one
SELECT CAST(COALESCE(CASE WHEN EXISTS(SELECT 1 FROM worker_starts WHERE session_id=s.id) THEN (SELECT caller_agent_id FROM worker_starts WHERE session_id=s.id ORDER BY created_at DESC,rowid DESC LIMIT 1) ELSE (SELECT agent_id FROM sessions WHERE id=json_extract(CASE WHEN json_valid(s.worker) THEN s.worker ELSE '{}' END,'$.owner')) END,'') AS TEXT) FROM sessions s WHERE s.id=?;

-- Bots.

-- name: TouchBotSession :exec
INSERT INTO sessions (id,node_id,harness,native_id,name,status,last_seen,last_active,online,created_at,agent_id)
	SELECT sqlc.arg(id),apps.id,'bot',apps.id,apps.name,'idle',sqlc.arg(last_seen),sqlc.arg(last_active),1,sqlc.arg(created_at),apps.id FROM apps WHERE apps.id=sqlc.arg(app_id) AND kind='bot' AND revoked_at IS NULL
	ON CONFLICT (node_id,harness,native_id) DO UPDATE SET name=excluded.name, last_seen=excluded.last_seen, last_active=excluded.last_active, online=1, agent_id=excluded.agent_id;

-- name: AppBotSession :one
SELECT s.id FROM sessions s JOIN apps a ON a.id=s.node_id WHERE a.id=? AND a.revoked_at IS NULL AND s.harness='bot' AND s.native_id=a.id;

-- name: TouchBotAliasSession :exec
INSERT INTO sessions (id,node_id,harness,native_id,name,status,last_seen,last_active,online,created_at,agent_id)
	VALUES (?,?,'bot',?,?,'idle',?,?,1,?,?)
	ON CONFLICT (node_id,harness,native_id) DO UPDATE SET last_seen=excluded.last_seen, last_active=excluded.last_active, online=1, agent_id=excluded.agent_id;

-- name: BotSessionID :one
SELECT id FROM sessions WHERE node_id=? AND harness='bot' AND native_id=?;

-- name: RenameBotSessions :exec
UPDATE sessions SET name=? WHERE harness='bot' AND native_id=?;

-- name: BotAliasNames :many
SELECT s.node_id, s.name, a.name AS app_name FROM sessions s JOIN apps a ON a.id=s.node_id WHERE s.harness='bot' AND substr(s.native_id,1,3)='as:' ORDER BY lower(s.name), s.id;

-- Busy stretches.

-- name: BusySince :one
SELECT busy_since FROM sessions WHERE id=?;

-- name: BusyState :one
SELECT status, busy_since FROM sessions WHERE id=? AND online=1;

-- name: StartBusy :exec
UPDATE sessions SET busy_since=? WHERE id=?;

-- name: EndBusy :exec
UPDATE sessions SET busy_since=0 WHERE id=? AND busy_since<>0;

-- name: ClearBusySince :exec
UPDATE sessions SET busy_since=0 WHERE id=?;

-- Idle checks and wakes.

-- name: CheckState :one
SELECT check_active,check_waiting,check_more,check_open,check_msgs,check_day,check_day_count,check_task_hash,check_announced_at,check_fingerprint,
	wake_day,wake_day_count,wake_streak,wake_open,wake_msgs FROM sessions WHERE id=?;

-- name: CheckAnswerState :one
SELECT check_active,check_waiting,check_more,check_open,check_msgs,check_day,check_day_count,
	wake_day,wake_day_count,wake_streak,wake_open,wake_msgs,name,node_id FROM sessions WHERE id=?;

-- name: MarkCheckSent :exec
UPDATE sessions SET check_active=?,check_waiting=1,check_more=?,check_day=?,check_day_count=?,check_task_hash=? WHERE id=?;

-- name: ResetCheckProgress :exec
UPDATE sessions SET check_more=0,check_open=0,check_msgs=0 WHERE id=?;

-- name: ClearCheckWaiting :exec
UPDATE sessions SET check_waiting=0 WHERE id=?;

-- name: AnswerCheckDone :exec
UPDATE sessions SET check_active=?,check_waiting=0,check_more=0,check_open=0,check_msgs=0,check_task_hash='' WHERE id=?;

-- name: AnswerCheckMore :exec
UPDATE sessions SET check_active=?,check_waiting=0,check_more=?,check_open=?,check_msgs=?,check_task_hash=? WHERE id=?;

-- name: AnswerCheckBlocked :exec
UPDATE sessions SET check_active=?,check_waiting=0,check_task_hash=? WHERE id=?;

-- name: SetWakeCounters :exec
UPDATE sessions SET wake_day=?,wake_day_count=?,wake_streak=?,wake_open=?,wake_msgs=? WHERE id=?;

-- name: RecordCheckAnnounce :exec
UPDATE sessions SET check_announced_at=?,check_fingerprint=? WHERE id=?;

-- name: WakeCountOn :one
SELECT CAST(COALESCE(SUM(wake_day_count),0) AS INTEGER) FROM sessions WHERE wake_day=?;

-- name: WakeCount :one
SELECT wake_day,wake_day_count FROM sessions WHERE id=?;

-- name: CountWake :exec
UPDATE sessions SET wake_day_count=CASE WHEN wake_day=sqlc.arg(day) THEN wake_day_count+1 ELSE 1 END, wake_day=sqlc.arg(day) WHERE id=sqlc.arg(id);

-- name: WaitsForOwner :one
SELECT EXISTS(SELECT 1 FROM sessions w WHERE w.id=? AND w.waiting<>'');

-- Activity and owner use.

-- name: CountOwnerReply :exec
UPDATE sessions SET owner_uses=MIN(1000000, (owner_uses >> MIN(30, MAX(0, (sqlc.arg(now) - sessions.owner_used_at) / sqlc.arg(day)))) + 1), owner_used_at=sqlc.arg(now) WHERE sessions.id=sqlc.arg(id) AND EXISTS (SELECT 1 FROM sessions o WHERE o.id=sqlc.arg(sender) AND o.harness=sqlc.arg(harness));

-- name: MarkBusyActivity :exec
UPDATE sessions SET harness_activity=MAX(harness_activity,CAST(sqlc.arg(at) AS INTEGER)) WHERE id=sqlc.arg(id) AND status='busy';

-- name: MarkProgressActivity :exec
UPDATE sessions SET harness_activity=MAX(harness_activity,CAST(sqlc.arg(at) AS INTEGER)), last_active=MAX(last_active,CAST(sqlc.arg(at) AS INTEGER)) WHERE id=sqlc.arg(id);

-- name: RecordOwnerUse :execresult
UPDATE sessions SET owner_uses=MIN(1000000, (owner_uses >> MIN(30, MAX(0, (sqlc.arg(now) - owner_used_at) / sqlc.arg(day)))) + 1), owner_used_at=sqlc.arg(now) WHERE id=sqlc.arg(id);

-- name: RecordOwnerPromptUse :execresult
UPDATE sessions SET owner_uses=MIN(1000000, (owner_uses >> MIN(30, MAX(0, (sqlc.arg(now) - owner_used_at) / sqlc.arg(day)))) + 1), owner_used_at=sqlc.arg(now), owner_typed_at=sqlc.arg(now) WHERE id=sqlc.arg(id);

-- name: SetSessionPin :execresult
UPDATE sessions SET pinned_at=CASE WHEN CAST(sqlc.arg(stamp) AS INTEGER)<>0 AND pinned_at<>0 THEN pinned_at ELSE CAST(sqlc.arg(stamp) AS INTEGER) END WHERE id=sqlc.arg(id) AND archived_at=0;

-- name: SetPeerTrust :exec
UPDATE sessions SET peer_trust=? WHERE id=?;

-- Lookups.

-- name: SessionNode :one
SELECT node_id FROM sessions WHERE id=?;

-- name: LiveNodeAndHarness :one
SELECT node_id,harness FROM sessions WHERE id=? AND archived_at=0;

-- name: SessionHarness :one
SELECT harness FROM sessions WHERE id=?;

-- name: SessionHarnessAndWorker :one
SELECT harness,worker FROM sessions WHERE id=?;

-- name: SessionAgentAndWorker :one
SELECT COALESCE(agent_id,''), worker FROM sessions WHERE id=?;

-- name: SessionAgentID :one
SELECT COALESCE(agent_id,'') FROM sessions WHERE id=?;

-- name: SessionNameAndTitle :one
SELECT name, title FROM sessions WHERE id=?;

-- name: NoticeName :one
SELECT CAST(COALESCE((SELECT NULLIF(name,'') FROM sessions WHERE id=sqlc.arg(id)),sqlc.arg(id)) AS TEXT);

-- name: SessionIdentity :one
SELECT CAST(COALESCE(s.repo_id,NULLIF(s.repo_project,''),s.announced_project) AS TEXT) AS project, COALESCE(s.agent_id,''), s.harness, s.worker FROM sessions s WHERE s.id=?;

-- name: IsRepoSession :one
SELECT EXISTS(SELECT 1 FROM sessions s WHERE s.id=sqlc.arg(id) AND s.node_id=sqlc.arg(node_id) AND COALESCE(s.repo_id,NULLIF(s.repo_project,''),s.announced_project)=sqlc.arg(project) AND s.worker='');

-- name: SessionHostname :one
SELECT n.hostname FROM sessions s JOIN nodes n ON n.id = s.node_id WHERE s.id = ?;

-- name: SessionNodeVersion :one
SELECT n.version FROM sessions s JOIN nodes n ON n.id=s.node_id WHERE s.id=?;

-- name: CountNodeSessions :one
SELECT COUNT(*) FROM sessions WHERE node_id = sqlc.arg(node_id) AND id IN (sqlc.arg(sender),sqlc.arg(recipient));

-- name: SessionsOfHarness :many
SELECT id FROM sessions WHERE harness=?;

-- name: MachineSessionOfHarness :one
SELECT id FROM sessions WHERE node_id=? AND harness=? LIMIT 1;

-- name: OnlineRepoLead :one
SELECT s.id FROM repos r
	JOIN agents a ON a.id=r.lead_agent_id
	JOIN sessions s ON s.id=a.lead_session
	WHERE r.id=? AND a.tombstone=0 AND s.online=1 AND s.archived_at=0 AND s.worker='' LIMIT 1;

-- name: ProjectKnown :one
SELECT EXISTS(SELECT 1 FROM projects WHERE projects.name=sqlc.arg(project) UNION ALL SELECT 1 FROM sessions WHERE sessions.repo_project=sqlc.arg(project));

-- name: UnarchivedSessionStates :many
SELECT id, online, last_seen FROM sessions WHERE archived_at=0 AND harness <> ?;

-- name: SeenSessionFolders :many
SELECT s.node_id, n.hostname, s.harness, s.cwd, s.online, s.last_seen,
	s.repo_root, s.repo_project, s.repo_remote, s.repo_worktree, s.no_project
	FROM sessions s JOIN nodes n ON n.id = s.node_id WHERE s.archived_at=0 AND s.harness != 'owner' ORDER BY s.last_seen DESC, s.id;

-- name: ModelUsage :many
SELECT model, COUNT(*) AS n FROM sessions
	WHERE node_id = ? AND harness = ? AND model != '' AND last_seen >= ? GROUP BY model;

-- name: SessionCountsByNode :many
SELECT node_id,
	CAST(COALESCE(SUM(CASE WHEN online = 1 AND harness != 'owner' THEN 1 ELSE 0 END), 0) AS INTEGER) AS sessions,
	CAST(COALESCE(SUM(CASE WHEN online = 1 AND worker != '' THEN 1 ELSE 0 END), 0) AS INTEGER) AS workers
	FROM sessions WHERE archived_at=0 GROUP BY node_id;

-- A bot has no daemon, so its online state comes from its last request.
-- name: SessionStateCounts :one
SELECT
	CAST(COALESCE(SUM(CASE WHEN online = 1 THEN 1 ELSE 0 END), 0) AS INTEGER) AS online,
	CAST(COALESCE(SUM(CASE WHEN online = 0 AND last_seen >= sqlc.arg(offline_since) THEN 1 ELSE 0 END), 0) AS INTEGER) AS offline_recent,
	CAST(COALESCE(SUM(CASE WHEN online = 0 THEN 1 ELSE 0 END), 0) AS INTEGER) AS offline_total
	FROM (SELECT last_seen,
		CASE WHEN harness='bot' THEN
			CASE WHEN last_seen > sqlc.arg(bot_seen_after) AND EXISTS(SELECT 1 FROM apps WHERE apps.id=sessions.node_id AND revoked_at IS NULL) THEN 1 ELSE 0 END
		ELSE online END AS online
		FROM sessions WHERE archived_at=0 AND harness != 'owner');

-- Announce and names.

-- name: AnnouncedAt :one
SELECT announced_at FROM sessions WHERE id=?;

-- name: Announce :exec
UPDATE sessions SET
	announced_project=CASE WHEN CAST(sqlc.arg(project) AS TEXT)='' THEN announced_project ELSE CAST(sqlc.arg(project) AS TEXT) END,
	capabilities=CASE WHEN CAST(sqlc.arg(keep_capabilities) AS BOOLEAN) THEN capabilities ELSE sqlc.arg(capabilities) END,
	task_started=CASE WHEN CAST(sqlc.arg(task) AS TEXT)='' OR task=CAST(sqlc.arg(task) AS TEXT) THEN task_started ELSE sqlc.arg(task_started) END,
	task=CASE WHEN CAST(sqlc.arg(task) AS TEXT)='' THEN task ELSE CAST(sqlc.arg(task) AS TEXT) END,
	expertise=CASE WHEN CAST(sqlc.arg(expertise) AS TEXT)='' THEN expertise ELSE CAST(sqlc.arg(expertise) AS TEXT) END,
	announced_at=sqlc.arg(announced_at) WHERE id=sqlc.arg(id);

-- name: RenameState :one
SELECT name, repo_project, cwd, worker FROM sessions WHERE id = ?;

-- name: LiveSessionName :one
SELECT s.name FROM sessions s
	WHERE s.online = 1 AND s.id <> ? AND s.name = ? LIMIT 1;

-- name: SetOwnerName :exec
UPDATE sessions SET name = ?, name_fixed = 1 WHERE id = ?;

-- name: SetAutomaticName :exec
UPDATE sessions SET name = ?, name_fixed = 0 WHERE id = ?;

-- Identity, agents and starts.

-- name: InactiveIdentity :one
SELECT EXISTS(SELECT 1 FROM sessions s WHERE s.id=? AND s.online=1
	AND (SELECT value FROM gateway_state WHERE key='graph_ref_gate')='1' AND
	(EXISTS(SELECT 1 FROM repos WHERE id=s.repo_id AND archived<>0) OR EXISTS(SELECT 1 FROM agents WHERE id=s.agent_id AND tombstone<>0)));

-- name: IsMachineOwner :one
SELECT EXISTS(SELECT 1 FROM sessions WHERE id=? AND node_id=? AND harness='owner' AND worker='');

-- name: AgentChangeState :one
SELECT harness,worker,COALESCE(agent_id,''),online FROM sessions WHERE id=?;

-- name: SetSessionAgent :exec
UPDATE sessions SET agent_id=? WHERE id=?;

-- name: SetStartedAgent :exec
UPDATE sessions SET agent_id=?, started_by=? WHERE id=?;

-- name: RunningRepoStart :one
SELECT EXISTS(SELECT 1 FROM sessions WHERE node_id=? AND harness=? AND native_id=? AND native_id<>'' AND online=1);

-- name: AgentStartState :one
SELECT EXISTS(SELECT 1 FROM agents WHERE agents.id=sqlc.arg(agent) AND tombstone=0) AS allowed,
	EXISTS(SELECT 1 FROM sessions r WHERE r.node_id=sqlc.arg(node_id) AND r.harness=sqlc.arg(harness) AND r.native_id=sqlc.arg(native_id)) AS registered,
	CAST((SELECT COALESCE(json_group_array(id),'[]') FROM sessions WHERE node_id=sqlc.arg(node_id)) AS TEXT) AS existing,
	CAST(COALESCE((SELECT role FROM agents WHERE agents.id=sqlc.arg(agent)),'') AS TEXT) AS role;

-- name: StartedSession :one
SELECT id,cwd,worker FROM sessions WHERE node_id=? AND harness=? AND native_id=?;

-- name: AttachedAgent :one
SELECT s.name,COALESCE(s.repo_id,''),COALESCE(a.display_name,s.agent_id,'') FROM sessions s LEFT JOIN agents a ON a.id=s.agent_id WHERE s.id=?;

-- Archive.

-- name: HasEndedRun :one
SELECT worker_run_active=0 AND EXISTS(SELECT 1 FROM worker_runs WHERE session_id=sessions.id AND ended_at>0) FROM sessions WHERE sessions.id=?;

-- name: ArchiveProject :one
SELECT CAST(CASE WHEN s.no_project<>0 THEN '' ELSE COALESCE(NULLIF(s.repo_project,''),s.announced_project) END AS TEXT) FROM sessions s WHERE s.id=?;

-- name: SetArchivedAt :exec
UPDATE sessions SET archived_at=? WHERE id=?;

-- name: AutoArchiveCandidates :many
SELECT s.id,s.cwd,CAST(MAX(s.last_active,s.last_seen,s.created_at) AS INTEGER) AS active FROM sessions s WHERE s.archived_at=0 AND s.online=0 AND s.pinned_at=0 AND s.owner_used_at<? AND s.harness NOT IN ('owner','cto','bot') AND s.id<>COALESCE((SELECT value FROM gateway_state WHERE key='cto_session'),'') AND NOT EXISTS(SELECT 1 FROM repos WHERE merger_session=s.id) ORDER BY s.id;

-- CTO.

-- name: MoveCTOSession :exec
UPDATE sessions SET node_id=? WHERE id=? AND harness='cto';

-- name: ResetCTOProfile :exec
UPDATE sessions SET name_fixed=0, function='', announced_project='', capabilities='[]', task='', expertise='', task_started=0, announced_at=0 WHERE id=?;

-- name: SetCTOPresence :exec
UPDATE sessions SET status=?, last_seen=? WHERE id=? AND node_id=? AND harness='cto' AND id=(SELECT value FROM gateway_state WHERE key='cto_session');

-- Resume and replace.

-- name: ResumeState :one
SELECT node_id,harness,native_id,online,status,replaced_by FROM sessions WHERE id=?;

-- name: CountSessionsByNative :one
SELECT COUNT(*) FROM sessions WHERE node_id=? AND harness=? AND native_id=?;

-- name: RebindNative :execresult
UPDATE sessions SET native_id=sqlc.arg(new_native) WHERE id=sqlc.arg(id) AND node_id=sqlc.arg(node_id) AND native_id=sqlc.arg(old_native) AND online=0;

-- name: RebindWakeNative :execresult
UPDATE sessions SET native_id=sqlc.arg(new_native) WHERE sessions.id=sqlc.arg(id) AND sessions.node_id=sqlc.arg(node_id) AND sessions.native_id=sqlc.arg(old_native)
	AND harness='claude' AND online=0 AND worker='' AND NOT EXISTS
	(SELECT 1 FROM sessions o WHERE o.node_id=sqlc.arg(node_id) AND o.harness='claude' AND o.native_id=sqlc.arg(new_native));

-- name: ReplacedState :one
SELECT node_id,name,replaced_by,online,status,COALESCE(agent_id,''),COALESCE(repo_id,'') FROM sessions WHERE id=?;

-- name: ReplacerState :one
SELECT node_id,name,worker,COALESCE(agent_id,'') FROM sessions WHERE id=?;

-- name: ReplacedBy :one
SELECT replaced_by FROM sessions WHERE id=?;

-- name: UnmarkReplaced :exec
UPDATE sessions SET replaced_by='', status=CASE WHEN status='replaced' THEN 'unknown' ELSE status END WHERE id=? AND replaced_by<>'';

-- name: MoveWorkerCaller :exec
UPDATE sessions SET worker=json_set(worker,'$.owner',CAST(sqlc.arg(new_owner) AS TEXT)) WHERE worker<>'' AND json_valid(worker) AND json_extract(worker,'$.owner')=sqlc.arg(old_owner);

-- name: MoveWorkerCallerOf :exec
UPDATE sessions SET worker=json_set(worker,'$.owner',CAST(sqlc.arg(new_owner) AS TEXT)) WHERE id=sqlc.arg(session) AND worker<>'' AND json_valid(worker);

-- name: MoveQueuedWorkerCaller :exec
UPDATE gateway_worker_queue SET owner=sqlc.arg(new_owner), caller=COALESCE((SELECT node_id FROM sessions WHERE sessions.id=sqlc.arg(new_owner)),caller), request=json_set(request,'$.owner_session',sqlc.arg(new_owner)) WHERE owner=sqlc.arg(old_owner) AND json_valid(request);

-- name: MoveWorkerStarts :exec
UPDATE worker_starts SET owner=sqlc.arg(new_owner), caller_agent_id=(SELECT agent_id FROM sessions WHERE sessions.id=sqlc.arg(new_owner)) WHERE owner=sqlc.arg(old_owner) AND state IN ('open','starting','not_started');

-- name: TakeName :exec
UPDATE sessions SET name=sqlc.arg(name), name_fixed=CASE WHEN sqlc.arg(name)=CAST(sqlc.arg(old_name) AS TEXT) THEN (SELECT o.name_fixed FROM sessions o WHERE o.id=sqlc.arg(old_id)) ELSE name_fixed END WHERE sessions.id=sqlc.arg(new_id);

-- name: MarkReplaced :exec
UPDATE sessions SET name='', name_fixed=0, replaced_by=?, online=0, status='replaced', waiting='' WHERE id=?;

-- name: TakeAgent :execresult
UPDATE sessions SET agent_id=sqlc.arg(agent) WHERE id=sqlc.arg(id) AND COALESCE(agent_id,'')<>sqlc.arg(agent);

-- name: TakeRepo :execresult
UPDATE sessions SET repo_id=sqlc.arg(repo) WHERE id=sqlc.arg(id) AND COALESCE(repo_id,'')<>sqlc.arg(repo);

-- Stalls.

-- A marked session that can no longer stall.
-- name: HasStaleStallMark :one
SELECT EXISTS(SELECT 1 FROM sessions WHERE stalled_since>0 AND (online=0 OR worker<>'' OR waiting<>''));

-- name: ClearStaleStallMarks :exec
UPDATE sessions SET stalled_since=0 WHERE stalled_since>0 AND (online=0 OR worker<>'' OR waiting<>'');

-- name: ClearStallMark :exec
UPDATE sessions SET stalled_since=0 WHERE id=?;

-- name: MarkStalled :exec
UPDATE sessions SET stalled_since=?,stall_asked_for=?,stall_asked_at=? WHERE id=?;

-- Wake and stand-down.

-- name: WakeBlocked :one
SELECT archived_at<>0 OR stood_down<>'' FROM sessions WHERE id=?;

-- name: ClearStopped :exec
UPDATE sessions SET stood_down='', stood_down_for='' WHERE id=? AND stood_down=? AND archived_at=0;

-- name: StoodDownState :one
SELECT s.stood_down, s.stood_down_for, CAST(COALESCE(s.repo_id,NULLIF(s.repo_project,''),s.announced_project) AS TEXT) AS project,
	CAST(COALESCE(NULLIF(s.name,''),NULLIF(s.title,''),s.id) AS TEXT) AS name, s.online<>0 AS online, s.archived_at<>0 AS archived
	FROM sessions s WHERE s.id=?;

-- name: ClaimWake :execresult
UPDATE sessions SET wake_attempted_at=sqlc.arg(at) WHERE id=sqlc.arg(id) AND wake_attempted_at<=sqlc.arg(not_after);

-- name: RecordWakeFailure :exec
UPDATE sessions SET wake_failed_at=?, wake_failed_reason=? WHERE id=?;

-- name: WakeFailureReason :one
SELECT wake_failed_reason FROM sessions WHERE id=? AND wake_failed_at>0;

-- name: ClearWakeFailure :exec
UPDATE sessions SET wake_failed_at=0,wake_failed_reason='' WHERE id=? AND wake_failed_at>0;

-- Session report skipping.

-- name: SessionLastSeen :one
SELECT last_seen FROM sessions WHERE id=?;

-- Standing loops.

-- name: StartLoop :exec
INSERT OR IGNORE INTO agent_loops(node,started_at) VALUES(?,?);

-- name: UnpauseLoop :exec
UPDATE agent_loops SET paused=0 WHERE node=?;

-- name: DeleteLoop :exec
DELETE FROM agent_loops WHERE node=?;

-- name: TouchLoop :exec
UPDATE agent_loops SET last_at=? WHERE node=?;

-- name: JudgeLoopTick :exec
UPDATE agent_loops SET counted=1,streak=?,day_progress=?,day=? WHERE node=?;

-- name: MarkLoopSent :exec
UPDATE agent_loops SET last_at=?,sent_at=?,session_id=?,day=?,day_ticks=?,day_progress=?,streak=?,last_open=?,last_msgs=?,
	announced=0,awaiting=1,counted=0 WHERE node=?;

-- name: PauseLoop :exec
UPDATE agent_loops SET paused=?,day=?,day_ticks=?,day_progress=?,last_at=? WHERE node=?;

-- name: AwaitingLoop :one
SELECT node,day,counted,day_progress,streak FROM agent_loops WHERE session_id=? AND awaiting=1;

-- name: RecordLoopResult :exec
UPDATE agent_loops SET announced=1,awaiting=0,counted=?,day_progress=?,streak=?,last_result=? WHERE node=?;

-- name: LoopPaused :one
SELECT paused FROM agent_loops WHERE node=?;

-- name: ResumeLoop :exec
UPDATE agent_loops SET paused=0,streak=0,announced=0,counted=1,last_at=0,started_at=0 WHERE node=?;
