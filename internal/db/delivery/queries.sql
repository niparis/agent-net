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

-- name: DueRetryMessageIDs :many
SELECT message_id FROM delivery_retries WHERE next_at <= sqlc.arg(now);

-- name: DeleteRetry :exec
DELETE FROM delivery_retries WHERE message_id=sqlc.arg(message_id);

-- name: DeleteRetryIfMessageIn :exec
DELETE FROM delivery_retries WHERE message_id=sqlc.arg(message_id)
  AND EXISTS (SELECT 1 FROM messages WHERE id=sqlc.arg(message_id) AND state=sqlc.arg(state));

-- name: DeleteRetriesOfConversationRequests :exec
DELETE FROM delivery_retries WHERE message_id IN (SELECT id FROM messages
  WHERE conversation_id=sqlc.arg(conversation_id) AND sender=sqlc.arg(sender) AND recipient=sqlc.arg(recipient)
    AND (type=sqlc.arg(request_type) OR is_order=1) AND state=sqlc.arg(state));

-- name: RetryAttempts :one
SELECT attempts FROM delivery_retries WHERE message_id=sqlc.arg(message_id);

-- name: UpsertRetry :exec
INSERT INTO delivery_retries(message_id,attempts,next_at) VALUES(sqlc.arg(message_id),sqlc.arg(attempts),sqlc.arg(next_at))
ON CONFLICT(message_id) DO UPDATE SET attempts=excluded.attempts,next_at=excluded.next_at;
