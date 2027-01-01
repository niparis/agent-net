-- name: MergeQueueWaits :many
SELECT c.project, CAST(t.claimed_by<>'' AS INTEGER) AS claimed, t.created_at
FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id
WHERE t.owner_node='/merger' AND c.state='open' AND (CAST(sqlc.arg(project) AS TEXT)='' OR c.project=sqlc.arg(project));

-- name: OpenChangeFileStats :many
SELECT c.project, c.id, r.diff_stat
FROM delivery_changes c JOIN delivery_revisions r ON r.change_id=c.id AND r.number=c.revision
WHERE c.state='open' AND (CAST(sqlc.arg(project) AS TEXT)='' OR c.project=sqlc.arg(project))
ORDER BY c.project, c.seq;

-- name: OpenChangeDiffs :many
SELECT c.id, c.branch, COALESCE(st.diff_stat,'') AS diff_stat
FROM delivery_changes c
LEFT JOIN delivery_revisions st ON st.change_id=c.id AND st.number=c.revision
WHERE c.project=sqlc.arg(project) AND c.state='open'
ORDER BY c.id;

-- name: FailedStepCountsByOrigin :many
SELECT CAST(json_extract(c.origin, '$.session_id') AS TEXT) AS session_id, e.step, COUNT(*) AS failures
FROM delivery_evidence e JOIN delivery_changes c ON c.id = e.change_id
WHERE e.result = 'fail' AND e.step IN ('accept', 'review', 'test')
  AND json_extract(c.origin, '$.session_id') IS NOT NULL
GROUP BY 1, 2;

-- name: ReleaseTagsInWindow :many
SELECT CAST(json_extract(fields, '$.tag') AS TEXT) AS tag, CAST(MIN(at) AS INTEGER) AS first_at
FROM delivery_evidence
WHERE step = 'release' AND json_extract(fields, '$.tag') IS NOT NULL AND json_extract(fields, '$.tag') <> ''
  AND at >= sqlc.arg(from_at) AND at < sqlc.arg(to_at)
GROUP BY tag
ORDER BY MIN(at) ASC;

-- name: ResetStoppedMergerTasks :exec
UPDATE delivery_step_tasks SET owner_node=sqlc.arg(owner_node),notices='{}',claimed_by='',urgent=1
WHERE owner_node='/merger'
  AND change_id IN (SELECT id FROM delivery_changes WHERE project=sqlc.arg(project));

-- name: ExpireStoppedMergerNotices :exec
UPDATE messages SET state='expired' WHERE state IN ('stored','dispatched','failed') AND id IN
 (SELECT d.value FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id JOIN json_each(t.notices) d
  WHERE c.project=sqlc.arg(project) AND t.owner_node='/merger');

-- name: ExpireConfiguredMergerNotices :exec
UPDATE messages SET state='expired' WHERE state IN ('stored','dispatched','failed') AND id IN
 (SELECT d.value FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id JOIN json_each(t.notices) d
  WHERE c.project=sqlc.arg(project) AND t.step=sqlc.arg(step) AND t.for_step=sqlc.arg(for_step)
    AND t.after_merge=sqlc.arg(after_merge) AND (t.after_merge=0 OR t.claimed_by=''));

-- name: ReassignConfiguredMergerTasks :exec
UPDATE delivery_step_tasks SET owner_node='/merger',notices='{}',claimed_by='',urgent=1
WHERE change_id IN (SELECT id FROM delivery_changes WHERE project=sqlc.arg(project))
  AND step=sqlc.arg(step) AND for_step=sqlc.arg(for_step) AND after_merge=sqlc.arg(after_merge)
  AND (after_merge=0 OR claimed_by='');

-- name: ClaimedTestTask :one
SELECT t.change_id, t.revision, CASE WHEN c.head_commit=sqlc.arg(head_commit) THEN 0 ELSE 1 END AS head_rank
FROM delivery_step_tasks t
JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
WHERE t.claimed_by=sqlc.arg(session) AND t.step=sqlc.arg(step) AND t.after_merge=0 AND c.state=sqlc.arg(state)
ORDER BY head_rank, t.created_at DESC, c.seq DESC
LIMIT 1;

-- name: InsertTestRun :exec
INSERT OR IGNORE INTO delivery_test_runs
 (id,change_id,revision,session,command,cwd,head_commit,exit_code,duration_ms,started_at,at)
 VALUES(sqlc.arg(id),sqlc.arg(change_id),sqlc.arg(revision),sqlc.arg(session),sqlc.arg(command),sqlc.arg(cwd),
        sqlc.arg(head_commit),sqlc.arg(exit_code),sqlc.arg(duration_ms),sqlc.arg(started_at),sqlc.arg(at));

-- name: TestRunsOfRevision :many
SELECT command, head_commit, exit_code, duration_ms FROM delivery_test_runs
WHERE change_id=sqlc.arg(change_id) AND revision=sqlc.arg(revision)
  AND (CAST(sqlc.arg(failed_only) AS INTEGER)=0 OR exit_code<>0)
ORDER BY seq;

-- name: FailedTestCommandsAtCommit :many
SELECT r.command FROM delivery_test_runs r
JOIN delivery_changes ch ON ch.id=r.change_id
WHERE ch.project=sqlc.arg(project) AND r.head_commit=sqlc.arg(head_commit) AND r.exit_code<>0;

-- name: SessionExists :one
SELECT EXISTS(SELECT 1 FROM sessions WHERE id=sqlc.arg(id));

-- name: SessionNodeID :one
SELECT node_id FROM sessions WHERE id=sqlc.arg(id);

-- name: SessionNodeHarness :one
SELECT s.node_id, s.harness, s.model, s.worker FROM sessions s JOIN nodes n ON n.id = s.node_id WHERE s.id = sqlc.arg(id);

-- name: SessionWorkerHarness :one
SELECT worker, harness FROM sessions WHERE id=sqlc.arg(id);

-- name: SameAgentSession :one
SELECT EXISTS(SELECT 1 FROM sessions r, sessions m WHERE r.id=sqlc.arg(reviewer) AND m.id=sqlc.arg(caller)
  AND (r.id=m.id OR (m.agent_id<>'' AND r.agent_id=m.agent_id)));

-- name: MergerOnOtherNode :one
SELECT EXISTS(SELECT 1 FROM repos WHERE id=sqlc.arg(project) AND merger_session<>'' AND merger_node<>'' AND merger_node<>sqlc.arg(machine));

-- name: MergerOnline :one
SELECT EXISTS(SELECT 1 FROM repos pm JOIN sessions s ON s.id=pm.merger_session WHERE pm.id=sqlc.arg(project) AND s.online=1);

-- name: RepoMergerIs :one
SELECT EXISTS(SELECT 1 FROM repos WHERE id=sqlc.arg(project) AND merger_session=sqlc.arg(session));

-- name: ResetTrainFails :exec
UPDATE repos SET train_fails=0,train_last_run=sqlc.arg(train_last_run) WHERE id=sqlc.arg(id);

-- name: TrainState :one
SELECT train_fails, train_last_run FROM repos WHERE id=sqlc.arg(id);

-- name: UpsertTrainState :exec
INSERT INTO repos(id,display_name,created_at,updated_at,train_fails,train_last_run)
VALUES(sqlc.arg(id),sqlc.arg(display_name),sqlc.arg(created_at),sqlc.arg(updated_at),sqlc.arg(train_fails),sqlc.arg(train_last_run))
ON CONFLICT(id) DO UPDATE SET train_fails=excluded.train_fails,train_last_run=excluded.train_last_run;

-- name: ChangeSeq :one
SELECT seq FROM delivery_changes WHERE id = sqlc.arg(id);

-- name: LatestEvidenceOfStep :one
SELECT result, commit_hash, CAST(COALESCE(NULLIF(reported_by,''),by_session) AS TEXT) AS reporter FROM delivery_evidence
WHERE change_id=sqlc.arg(change_id) AND revision=sqlc.arg(revision) AND step=sqlc.arg(step) AND for_step=sqlc.arg(for_step) AND after_merge=sqlc.arg(after_merge)
ORDER BY seq DESC LIMIT 1;

-- name: OtherOwnerTaskExists :one
SELECT EXISTS(SELECT 1 FROM delivery_step_tasks WHERE change_id=sqlc.arg(change_id) AND revision=sqlc.arg(revision) AND step=sqlc.arg(step) AND for_step=sqlc.arg(for_step) AND after_merge=0 AND owner_node<>sqlc.arg(owner_node));

-- name: ChangeRevisions :many
SELECT change_id, number, branch, commit_hash, uncommitted, at FROM delivery_revisions WHERE change_id = sqlc.arg(change_id) ORDER BY number;

-- name: InsertChange :exec
INSERT INTO delivery_changes(id, project, machine, branch, target_branch, base_commit, head_commit, uncommitted, revision, origin, caller, title, difficulty, state, merged_commit, created_at, updated_at, done)
VALUES(sqlc.arg(id),sqlc.arg(project),sqlc.arg(machine),sqlc.arg(branch),sqlc.arg(target_branch),sqlc.arg(base_commit),sqlc.arg(head_commit),sqlc.arg(uncommitted),sqlc.arg(revision),sqlc.arg(origin),sqlc.arg(caller),sqlc.arg(title),sqlc.arg(difficulty),sqlc.arg(state),sqlc.arg(merged_commit),sqlc.arg(created_at),sqlc.arg(updated_at),sqlc.arg(done));

-- name: UpdateChange :exec
UPDATE delivery_changes SET machine=sqlc.arg(machine), branch=sqlc.arg(branch), target_branch=sqlc.arg(target_branch), base_commit=sqlc.arg(base_commit), head_commit=sqlc.arg(head_commit), uncommitted=sqlc.arg(uncommitted), revision=sqlc.arg(revision),
  origin=sqlc.arg(origin), title=sqlc.arg(title), difficulty=sqlc.arg(difficulty), state=sqlc.arg(state), merged_commit=sqlc.arg(merged_commit), updated_at=sqlc.arg(updated_at), done=sqlc.arg(done)
WHERE id=sqlc.arg(id);

-- name: SetRevisionDiffStat :execresult
UPDATE delivery_revisions SET diff_stat=sqlc.arg(value) WHERE change_id=sqlc.arg(change_id) AND number=sqlc.arg(number);

-- name: SetRevisionHandbackCheck :execresult
UPDATE delivery_revisions SET handback_check=sqlc.arg(value) WHERE change_id=sqlc.arg(change_id) AND number=sqlc.arg(number);

-- name: InsertRevision :exec
INSERT INTO delivery_revisions(change_id, number, branch, commit_hash, uncommitted, at)
VALUES(sqlc.arg(change_id),sqlc.arg(number),sqlc.arg(branch),sqlc.arg(commit_hash),sqlc.arg(uncommitted),sqlc.arg(at));

-- name: InsertEvidence :exec
INSERT INTO delivery_evidence(change_id, revision, step, for_step, after_merge, result, commit_hash, fields, by_session, reported_by, by_model, by_model_family, note, at)
VALUES(sqlc.arg(change_id),sqlc.arg(revision),sqlc.arg(step),sqlc.arg(for_step),sqlc.arg(after_merge),sqlc.arg(result),sqlc.arg(commit_hash),sqlc.arg(fields),sqlc.arg(by_session),sqlc.arg(reported_by),sqlc.arg(by_model),sqlc.arg(by_model_family),sqlc.arg(note),sqlc.arg(at));

-- name: RevisionHandbackCheck :one
SELECT handback_check FROM delivery_revisions WHERE change_id=sqlc.arg(change_id) AND number=sqlc.arg(number);

-- name: RevisionDiffStat :one
SELECT diff_stat FROM delivery_revisions WHERE change_id=sqlc.arg(change_id) AND number=sqlc.arg(number);

-- name: ChangeListHandbackChecks :many
SELECT r.change_id, r.handback_check FROM json_each(sqlc.arg(keys)) j
JOIN delivery_revisions r ON r.change_id=json_extract(j.value,'$.id') AND r.number=json_extract(j.value,'$.revision');

-- name: TrainTipCandidates :many
WITH mc(id, project, revision, merged_commit) AS (
  SELECT id, project, revision, merged_commit FROM delivery_changes WHERE project=sqlc.arg(project)
  UNION ALL SELECT CAST(sqlc.arg(change_id) AS TEXT), CAST(sqlc.arg(project) AS TEXT), CAST(sqlc.arg(revision) AS INTEGER), CAST(sqlc.arg(merged_commit) AS TEXT))
SELECT mc.id FROM mc WHERE mc.merged_commit<>''
AND NOT EXISTS (SELECT 1 FROM delivery_evidence x WHERE x.change_id=mc.id AND x.step=sqlc.arg(step) AND x.after_merge=1 AND x.commit_hash=mc.merged_commit)
AND EXISTS (SELECT 1 FROM delivery_evidence e WHERE e.change_id=mc.id AND e.revision=mc.revision AND e.step=sqlc.arg(step) AND e.after_merge=0 AND e.result=sqlc.arg(result)
  AND json_extract(e.fields,'$.suite')=sqlc.arg(suite)
  AND (COALESCE(NULLIF(json_extract(e.fields,'$.tested_commit'),''),e.commit_hash)=mc.merged_commit OR EXISTS (
    SELECT 1 FROM mc d JOIN delivery_evidence de ON de.change_id=d.id AND de.revision=d.revision
    WHERE d.project=mc.project AND d.merged_commit=COALESCE(NULLIF(json_extract(e.fields,'$.tested_commit'),''),e.commit_hash)
    AND de.step=sqlc.arg(step) AND de.after_merge=0 AND de.result=sqlc.arg(result) AND json_extract(de.fields,'$.suite')=sqlc.arg(suite)
    AND COALESCE(NULLIF(json_extract(de.fields,'$.tested_commit'),''),de.commit_hash)=d.merged_commit)));

-- name: ChangeClaimants :many
SELECT DISTINCT claimed_by FROM delivery_step_tasks WHERE change_id=sqlc.arg(change_id) AND claimed_by<>'' ORDER BY claimed_by;

-- name: ObsoleteStepTaskChanges :many
SELECT c.id, c.state FROM delivery_changes c
WHERE c.id IN (SELECT change_id FROM delivery_step_tasks)
AND (c.state IN ('done','stopped') OR (c.state='merged' AND EXISTS (
  SELECT 1 FROM delivery_step_tasks t WHERE t.change_id=c.id AND t.after_merge=0)));

-- name: InsertMessage :exec
INSERT INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
VALUES(sqlc.arg(id),sqlc.arg(conversation_id),sqlc.arg(parent_id),sqlc.arg(sender),sqlc.arg(recipient),sqlc.arg(type),sqlc.arg(body),0,sqlc.arg(idem_key),sqlc.arg(created_at),sqlc.arg(expires_at),sqlc.arg(state));

-- name: InsertMessageOnce :execresult
INSERT INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
VALUES(sqlc.arg(id),sqlc.arg(conversation_id),sqlc.arg(parent_id),sqlc.arg(sender),sqlc.arg(recipient),sqlc.arg(type),sqlc.arg(body),0,sqlc.arg(idem_key),sqlc.arg(created_at),sqlc.arg(expires_at),sqlc.arg(state))
ON CONFLICT(sender, idem_key) DO NOTHING;

-- name: RecentStepNotice :one
SELECT EXISTS(SELECT 1 FROM messages m INDEXED BY messages_recipient
WHERE m.recipient=sqlc.arg(recipient) AND m.sender='agent-net' AND m.idem_key GLOB 'step_*' AND m.state<>'expired'
AND m.created_at>=sqlc.arg(since));

-- name: ClearTaskUrgent :exec
UPDATE delivery_step_tasks SET urgent=0 WHERE change_id=sqlc.arg(change_id) AND revision=sqlc.arg(revision) AND step=sqlc.arg(step) AND for_step=sqlc.arg(for_step) AND after_merge=sqlc.arg(after_merge);

-- name: StepTaskDeliverable :one
SELECT EXISTS(SELECT 1 FROM delivery_step_tasks t
JOIN delivery_changes c ON c.id=t.change_id
WHERE t.change_id=sqlc.arg(change_id) AND t.revision=sqlc.arg(revision) AND t.step=sqlc.arg(step) AND t.for_step=sqlc.arg(for_step) AND t.after_merge=sqlc.arg(after_merge)
AND t.revision=c.revision AND t.claimed_by='' AND t.owner_node=sqlc.arg(owner_node)
AND ((t.after_merge=0 AND c.state='open') OR (t.after_merge=1 AND c.state='merged')));

-- name: ReviewerStepTaskDeliverable :one
SELECT EXISTS(SELECT 1 FROM delivery_step_tasks t
JOIN delivery_changes c ON c.id=t.change_id
WHERE t.change_id=sqlc.arg(change_id) AND t.revision=sqlc.arg(revision) AND t.step=sqlc.arg(step) AND t.for_step=sqlc.arg(for_step) AND t.after_merge=sqlc.arg(after_merge)
AND t.revision=c.revision AND (t.claimed_by='' OR t.claimed_by=sqlc.arg(session)) AND t.owner_node=sqlc.arg(owner_node)
AND ((t.after_merge=0 AND c.state='open') OR (t.after_merge=1 AND c.state='merged')));

-- name: AttachStepNotice :execresult
UPDATE delivery_step_tasks SET notices=json_patch(notices,json_object(sqlc.arg(session),sqlc.arg(message_id))),last_notice_at=sqlc.arg(at)
WHERE delivery_step_tasks.change_id=sqlc.arg(change_id) AND delivery_step_tasks.revision=sqlc.arg(revision) AND delivery_step_tasks.step=sqlc.arg(step) AND delivery_step_tasks.for_step=sqlc.arg(for_step) AND delivery_step_tasks.after_merge=sqlc.arg(after_merge)
AND delivery_step_tasks.claimed_by='' AND delivery_step_tasks.owner_node=sqlc.arg(owner_node)
AND EXISTS(SELECT 1 FROM delivery_changes c WHERE c.id=delivery_step_tasks.change_id AND c.revision=delivery_step_tasks.revision
AND ((delivery_step_tasks.after_merge=0 AND c.state='open') OR (delivery_step_tasks.after_merge=1 AND c.state='merged')));

-- name: AttachReviewerNotice :execresult
UPDATE delivery_step_tasks SET notices=json_patch(notices,json_object(sqlc.arg(session),sqlc.arg(message_id))),last_notice_at=sqlc.arg(at)
WHERE delivery_step_tasks.change_id=sqlc.arg(change_id) AND delivery_step_tasks.revision=sqlc.arg(revision) AND delivery_step_tasks.step=sqlc.arg(step) AND delivery_step_tasks.for_step=sqlc.arg(for_step) AND delivery_step_tasks.after_merge=sqlc.arg(after_merge)
AND (delivery_step_tasks.claimed_by='' OR delivery_step_tasks.claimed_by=sqlc.arg(reviewer)) AND delivery_step_tasks.owner_node=sqlc.arg(owner_node)
AND EXISTS(SELECT 1 FROM delivery_changes c WHERE c.id=delivery_step_tasks.change_id AND c.revision=delivery_step_tasks.revision
AND ((delivery_step_tasks.after_merge=0 AND c.state='open') OR (delivery_step_tasks.after_merge=1 AND c.state='merged')));

-- name: DeleteStepNodeMarks :exec
DELETE FROM gateway_state WHERE key GLOB sqlc.arg(pattern);

-- name: InsertStepTaskIgnore :execresult
INSERT OR IGNORE INTO delivery_step_tasks (change_id,revision,step,for_step,after_merge,owner_node,created_at)
VALUES(sqlc.arg(change_id),sqlc.arg(revision),sqlc.arg(step),sqlc.arg(for_step),sqlc.arg(after_merge),sqlc.arg(owner_node),sqlc.arg(created_at));

-- name: InsertClaimedStepTaskIgnore :exec
INSERT OR IGNORE INTO delivery_step_tasks(change_id,revision,step,for_step,after_merge,owner_node,claimed_by,created_at)
VALUES(sqlc.arg(change_id),sqlc.arg(revision),sqlc.arg(step),sqlc.arg(for_step),sqlc.arg(after_merge),sqlc.arg(owner_node),sqlc.arg(claimed_by),sqlc.arg(created_at));

-- name: StepTaskQueued :one
SELECT EXISTS(SELECT 1 FROM delivery_step_tasks WHERE change_id=sqlc.arg(change_id) AND revision=sqlc.arg(revision) AND step=sqlc.arg(step) AND for_step=sqlc.arg(for_step) AND after_merge=sqlc.arg(after_merge));

-- name: TaskOwnerClaim :one
SELECT owner_node, claimed_by FROM delivery_step_tasks WHERE change_id=sqlc.arg(change_id) AND revision=sqlc.arg(revision) AND step=sqlc.arg(step) AND for_step=sqlc.arg(for_step) AND after_merge=sqlc.arg(after_merge);

-- name: ClaimStepTask :exec
UPDATE delivery_step_tasks SET claimed_by=sqlc.arg(session)
WHERE change_id=sqlc.arg(change_id) AND revision=sqlc.arg(revision) AND step=sqlc.arg(step) AND for_step=sqlc.arg(for_step) AND after_merge=sqlc.arg(after_merge);

-- name: NameReviewerTask :execresult
UPDATE delivery_step_tasks SET claimed_by=sqlc.arg(reviewer)
WHERE change_id=sqlc.arg(change_id) AND revision=sqlc.arg(revision) AND step=sqlc.arg(step) AND for_step=sqlc.arg(for_step) AND after_merge=sqlc.arg(after_merge) AND owner_node=sqlc.arg(owner_node);

-- name: ReviewerTaskRevision :one
SELECT c.revision FROM delivery_step_tasks t
JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
WHERE t.change_id=sqlc.arg(change_id) AND t.step=sqlc.arg(step) AND t.for_step=sqlc.arg(for_step) AND t.after_merge=sqlc.arg(after_merge) AND t.claimed_by=sqlc.arg(claimed_by) AND t.owner_node=sqlc.arg(owner_node);

-- name: RevisionTaskOwners :many
SELECT step, for_step, after_merge, owner_node FROM delivery_step_tasks
WHERE change_id=sqlc.arg(change_id) AND revision=sqlc.arg(revision);

-- name: ChangeListTaskOwners :many
SELECT t.change_id, t.step, t.for_step, t.after_merge, t.owner_node, t.claimed_by
FROM json_each(sqlc.arg(keys)) j
JOIN delivery_step_tasks t ON t.change_id=json_extract(j.value,'$.id') AND t.revision=json_extract(j.value,'$.revision');

-- name: OnlineMergerProjects :many
SELECT pm.id FROM repos pm JOIN sessions s ON s.id=pm.merger_session AND s.online=1
WHERE pm.id IN (SELECT value FROM json_each(sqlc.arg(projects)));

-- name: SetGatewayState :exec
INSERT INTO gateway_state(key,value,updated_at) VALUES(sqlc.arg(key),sqlc.arg(value),sqlc.arg(updated_at))
ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at;

-- A session that is replaced hands its open and merged changes, and the steps
-- it has claimed on them, to the new session. Done and stopped changes keep
-- their history under the old session.

-- name: MoveChangeCaller :execrows
UPDATE delivery_changes SET caller=sqlc.arg(new_caller), updated_at=sqlc.arg(now)
WHERE caller=sqlc.arg(old_caller) AND state IN ('open','merged');

-- name: MoveStepClaims :execrows
UPDATE delivery_step_tasks SET claimed_by=sqlc.arg(new_session)
WHERE claimed_by=sqlc.arg(old_session) AND change_id IN (SELECT id FROM delivery_changes WHERE state IN ('open','merged'));
