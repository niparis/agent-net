-- The fixed-shape statements of the nodes domain: the nodes, projects,
-- mcp_servers and events tables, and the repos names the gateway shows for
-- projects. A statement built at run time is in dynamic.go.

-- Enrollment and tokens.

-- name: InsertInvitedNode :exec
INSERT INTO nodes (id, hostname, reported_hostname, os, token_hash, created_at, state, code_hash, expires_at, used_at)
VALUES (sqlc.arg(id), '', '', '', sqlc.arg(token_hash), sqlc.arg(created_at), 'invited', sqlc.arg(code_hash), sqlc.arg(expires_at), 0);

-- name: CountValidEnrollCode :one
SELECT COUNT(*) FROM nodes WHERE code_hash = sqlc.arg(code_hash) AND state = 'invited' AND used_at = 0 AND expires_at > sqlc.arg(now);

-- name: ConsumeEnrollCode :execrows
UPDATE nodes SET used_at = sqlc.arg(now) WHERE code_hash = sqlc.arg(code_hash) AND state = 'invited' AND used_at = 0 AND expires_at > sqlc.arg(now);

-- name: InsertNode :exec
INSERT INTO nodes (id, hostname, reported_hostname, os, token_hash, created_at) VALUES (?,?,?,?,?,?);

-- name: NodeByTokenHash :one
SELECT id,pending_token_hash FROM nodes WHERE removed=0 AND state='enrolled' AND (token_hash=sqlc.arg(hash) OR pending_token_hash=sqlc.arg(hash));

-- name: PromotePendingToken :exec
UPDATE nodes SET token_hash=pending_token_hash,pending_token_hash='' WHERE id=sqlc.arg(id) AND pending_token_hash=sqlc.arg(hash);

-- name: StageNodeToken :execrows
UPDATE nodes SET pending_token_hash=? WHERE id=? AND removed=0;

-- name: ConfirmNodeToken :execrows
UPDATE nodes SET token_hash=sqlc.arg(hash),pending_token_hash='' WHERE id=sqlc.arg(id) AND removed=0 AND (pending_token_hash=sqlc.arg(hash) OR token_hash=sqlc.arg(hash));

-- name: TombstoneNode :execrows
UPDATE nodes SET removed=1,token_hash='removed:'||id,pending_token_hash='' WHERE id=? AND removed=0;

-- name: NodeRemoved :one
SELECT removed FROM nodes WHERE id=?;

-- What a machine reports.

-- name: SetReportedHostname :exec
UPDATE nodes SET reported_hostname = sqlc.arg(hostname),
	hostname = CASE WHEN display_name != '' THEN display_name ELSE sqlc.arg(hostname) END WHERE id = sqlc.arg(id);

-- name: SetNodeVersionSeen :exec
UPDATE nodes SET version = ?, seen_at = ? WHERE id = ?;

-- name: SetNodeSeen :exec
UPDATE nodes SET seen_at = sqlc.arg(at) WHERE id = sqlc.arg(id) AND seen_at < sqlc.arg(at);

-- name: SetNodeLaunch :exec
UPDATE nodes SET launch = ? WHERE id = ?;

-- name: NodeVersion :one
SELECT version FROM nodes WHERE id = ?;

-- name: NodeHostname :one
SELECT hostname FROM nodes WHERE id = ?;

-- name: NodeGraphRefsSupported :one
SELECT graph_refs_supported FROM nodes WHERE id=?;

-- name: SetNodeTimeZone :exec
UPDATE nodes SET time_zone=?,time_zone_updated_at=? WHERE id=?;

-- name: ClearNodeTailscale :exec
UPDATE nodes SET tailscale_ip='',tailscale_updated_at=0 WHERE id=?;

-- name: SetNodeTailscale :exec
UPDATE nodes SET tailscale_ip=?,tailscale_updated_at=? WHERE id=?;

-- name: NodeHarnesses :one
SELECT harnesses, harnesses_at FROM nodes WHERE id = ?;

-- name: SetNodeHarnesses :exec
UPDATE nodes SET harnesses = ?, harnesses_at = ? WHERE id = ?;

-- name: ClearNodeHealth :exec
UPDATE nodes SET health_report='',health_reported_at=0 WHERE id=?;

-- name: SetNodeHealth :exec
UPDATE nodes SET health_report=?,health_reported_at=? WHERE id=?;

-- name: NodeHealth :one
SELECT health_report,health_reported_at FROM nodes WHERE id=? AND health_report<>'';

-- Names and lookups.

-- name: NodeReportedHostname :one
SELECT reported_hostname FROM nodes WHERE id = ?;

-- name: OtherNodeNamed :one
SELECT id FROM nodes WHERE id != sqlc.arg(id) AND lower(hostname) = lower(CAST(sqlc.arg(name) AS TEXT)) LIMIT 1;

-- name: SetNodeDisplayName :exec
UPDATE nodes SET display_name = ?, hostname = ? WHERE id = ?;

-- name: ListNodes :many
-- gateway/topic_events.go nodeColumns names the columns read here: keep them equal.
SELECT n.id, n.hostname, n.os, n.version, n.seen_at, n.harnesses, n.launch, n.display_name, n.reported_hostname, n.time_zone, n.tailscale_ip,
	n.silence_dropped_at, n.silence_asleep_from, n.silence_asleep_to, n.silence_silent_at
FROM nodes n WHERE n.state='enrolled' AND n.seen_at > 0 AND n.removed=0 ORDER BY n.hostname, n.id;

-- name: NodeIDByID :one
SELECT id FROM nodes WHERE id = ?;

-- name: NodeIDsByHostname :many
SELECT id FROM nodes WHERE hostname = ?;

-- name: NodeIDsByIDOrHostname :many
SELECT id FROM nodes WHERE id = sqlc.arg(name) OR hostname = sqlc.arg(name);

-- name: MachineTargets :many
SELECT id,hostname FROM nodes WHERE (hostname=sqlc.arg(name) OR id=sqlc.arg(name)) AND removed=0 ORDER BY id;

-- name: RepoTargets :many
SELECT id,display_name FROM repos WHERE display_name=? ORDER BY id;

-- name: AgentTargets :many
SELECT id,display_name FROM agents WHERE display_name=? AND tombstone=0 ORDER BY id;

-- Sleep and silence.

-- name: NodeSeenAt :one
SELECT seen_at FROM nodes WHERE id=?;

-- name: NodeSleepSpan :one
SELECT silence_asleep_from,silence_asleep_to FROM nodes WHERE id=?;

-- name: NodeSilence :one
SELECT silence_dropped_at,silence_asleep_from,silence_asleep_to,silence_silent_at FROM nodes WHERE id=?;

-- name: OpenOutageKeepingSleep :exec
UPDATE nodes SET silence_dropped_at=?,silence_silent_at=0 WHERE id=?;

-- name: OpenOutage :exec
UPDATE nodes SET silence_dropped_at=?,silence_asleep_from=0,silence_asleep_to=0,silence_silent_at=0 WHERE id=?;

-- name: ClearOutage :exec
UPDATE nodes SET silence_dropped_at=0,silence_asleep_from=0,silence_asleep_to=0,silence_silent_at=0 WHERE id=?;

-- name: SetOngoingSleep :exec
UPDATE nodes SET silence_asleep_from=?,silence_asleep_to=0,silence_silent_at=0 WHERE id=?;

-- name: SetSleepSpan :exec
UPDATE nodes SET silence_asleep_from=?,silence_asleep_to=?,silence_silent_at=0 WHERE id=?;

-- name: UnmarkedOutages :many
SELECT n.id,n.silence_dropped_at,n.silence_asleep_from,n.silence_asleep_to,n.silence_silent_at,
	CAST(COALESCE(NULLIF(n.display_name,''),NULLIF(n.hostname,''),n.id) AS TEXT) AS host
FROM nodes n
WHERE n.silence_dropped_at>0 AND n.silence_silent_at=0 AND n.silence_dropped_at<=?;

-- name: MarkSilent :execrows
UPDATE nodes SET silence_silent_at=? WHERE id=? AND silence_silent_at=0;

-- The project registry.

-- name: CountProjectsAt :one
SELECT COUNT(*) FROM projects WHERE node_id = ? AND path = ?;

-- name: UpdateProject :exec
UPDATE projects SET name = ?, remote = ?, default_branch = ?, checked_at = ?, graph_excluded = ?
WHERE node_id = ? AND path = ?;

-- name: InsertProject :exec
INSERT INTO projects (node_id, path, name, remote, default_branch, added_by_session,
	added_by_harness, added_at, checked_at, graph_excluded) VALUES (?,?,?,?,?,?,?,?,?,?);

-- name: ProjectsByPath :many
SELECT path, name, remote, default_branch FROM projects WHERE node_id = ? AND path = ?;

-- name: ProjectsByName :many
SELECT path, name, remote, default_branch FROM projects WHERE node_id = sqlc.arg(node_id) AND lower(name) = lower(CAST(sqlc.arg(name) AS TEXT)) ORDER BY path;

-- name: DeleteProject :exec
DELETE FROM projects WHERE node_id = ? AND path = ?;

-- name: RegisteredProjects :many
SELECT p.node_id, COALESCE(n.hostname, '') AS hostname, p.path, p.name, p.remote, p.default_branch,
	p.added_by_session, p.added_by_harness, p.added_at, p.checked_at
FROM projects p LEFT JOIN nodes n ON n.id = p.node_id ORDER BY p.path;

-- Project display names.

-- name: RepoDisplayName :one
SELECT CAST(COALESCE(NULLIF(display_name,id),'') AS TEXT) FROM repos WHERE id=?;

-- name: RepoDisplayNames :many
SELECT id,display_name FROM repos WHERE display_name<>'' AND display_name<>id;

-- name: UpsertRepoDisplayName :exec
INSERT INTO repos(id,display_name,created_at,updated_at) VALUES(?,?,?,?) ON CONFLICT(id) DO UPDATE SET display_name=excluded.display_name,updated_at=excluded.updated_at;

-- MCP registry. spec and tools are bound as blobs, as the rows already are.

-- name: InsertMCPServer :exec
INSERT INTO mcp_servers (name, node_id, spec, enabled, added_by_node, added_by_session,
	added_by_harness, added_at, health, health_detail, health_at, tools)
VALUES (sqlc.arg(name), sqlc.arg(node_id), CAST(sqlc.arg(spec) AS BLOB), sqlc.arg(enabled), sqlc.arg(added_by_node), sqlc.arg(added_by_session),
	sqlc.arg(added_by_harness), sqlc.arg(added_at), sqlc.arg(health), sqlc.arg(health_detail), sqlc.arg(health_at), CAST(sqlc.arg(tools) AS BLOB));

-- name: MCPServer :one
SELECT m.name, m.node_id, COALESCE(n.hostname, '') AS hostname, m.spec, m.enabled, m.added_by_node,
	m.added_by_session, m.added_by_harness, m.added_at, m.health, m.health_detail, m.health_at, m.tools
FROM mcp_servers m LEFT JOIN nodes n ON n.id = m.node_id
WHERE m.name = ?;

-- name: MCPServers :many
SELECT m.name, m.node_id, COALESCE(n.hostname, '') AS hostname, m.spec, m.enabled, m.added_by_node,
	m.added_by_session, m.added_by_harness, m.added_at, m.health, m.health_detail, m.health_at, m.tools
FROM mcp_servers m LEFT JOIN nodes n ON n.id = m.node_id ORDER BY m.name;

-- name: DeleteMCPServer :execrows
DELETE FROM mcp_servers WHERE name = ?;

-- name: SetMCPEnabled :execrows
UPDATE mcp_servers SET enabled = ? WHERE name = ?;

-- name: SetMCPReport :exec
UPDATE mcp_servers SET health = sqlc.arg(health), health_detail = sqlc.arg(health_detail), health_at = sqlc.arg(health_at), tools = CAST(sqlc.arg(tools) AS BLOB) WHERE name = sqlc.arg(name);

-- Events.

-- name: InsertEvent :exec
INSERT INTO events (at, kind, node_id, session_id, message_id, detail) VALUES (?,?,?,?,?,?);

-- name: EventDetails :many
SELECT detail FROM events WHERE kind = ? ORDER BY id;

-- name: DeleteEventsBefore :execrows
DELETE FROM events WHERE at < ?;

-- sqlc leaves sqlc.arg as typed inside ORDER BY, so that one names the
-- parameter by number.
-- name: NodeNameByHostname :one
SELECT CAST(COALESCE(NULLIF(display_name, ''), NULLIF(reported_hostname, ''), hostname) AS TEXT) AS name
FROM nodes WHERE lower(reported_hostname) = lower(sqlc.arg(host)) OR lower(hostname) = lower(sqlc.arg(host))
ORDER BY CASE WHEN lower(reported_hostname) = lower(?1) THEN 0 ELSE 1 END LIMIT 1;

-- The receiver of a file upload must be an enrolled machine.
-- name: EnrolledNodeCount :one
SELECT COUNT(*) FROM nodes WHERE id = ? AND removed = 0 AND state = 'enrolled';
