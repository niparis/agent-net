-- The org domain's fixed-shape statements. Hand-built WHERE clauses, and the
-- statements whose caller offers only a narrow querier, live in dynamic.go.

-- name: AgentLive :one
SELECT EXISTS(SELECT 1 FROM agents WHERE id = sqlc.arg(id) AND tombstone=0) AS live;

-- name: AgentScopeRows :many
SELECT a.id, COALESCE(a.lead_session,'') AS lead_session,
  COALESCE(ns.kind,'') AS kind, COALESCE(ns.over_ref,'') AS over_ref,
  COALESCE(ns.note,'') AS note, COALESCE(ns.set_by,'') AS set_by,
  COALESCE(ns.set_at,0) AS set_at
FROM agents a LEFT JOIN node_scopes ns ON ns.node=a.id
WHERE a.id IN (sqlc.slice(ids))
ORDER BY a.id, ns.kind, ns.over_ref;

-- name: AgentSoleLedRepo :one
SELECT CAST(CASE WHEN count(*)=1 THEN min(id) ELSE '' END AS TEXT) AS repo
FROM repos WHERE lead_agent_id = CAST(sqlc.arg(agent) AS TEXT) AND archived=0;

-- name: BotOrMergerRole :one
SELECT CAST(COALESCE((SELECT role FROM agents WHERE id = sqlc.arg(agent) AND role IN ('bot','merger')),'') AS TEXT) AS role;

-- name: Repos :many
SELECT id, display_name, lead_agent_id, created_at, updated_at, archived<>0 AS archived
FROM repos ORDER BY id;

-- name: Agents :many
SELECT id, display_name, role, created_at, updated_at, tombstone
FROM agents ORDER BY id;

-- name: RepoLedByAgent :many
SELECT id FROM repos WHERE lead_agent_id = CAST(sqlc.arg(agent) AS TEXT);

-- name: CharterValue :one
SELECT value FROM charter_values
WHERE level = sqlc.arg(level) AND scope = sqlc.arg(scope) AND attr = sqlc.arg(attr);

-- name: CharterValuesByScope :many
SELECT attr, value FROM charter_values
WHERE level = sqlc.arg(level) AND scope = sqlc.arg(scope)
ORDER BY attr;

-- name: CharterValuesInScopes :many
SELECT scope, attr, value FROM charter_values
WHERE level = sqlc.arg(level) AND scope IN (sqlc.slice(scopes))
ORDER BY scope, attr;

-- name: PutCharterValue :exec
INSERT INTO charter_values(level,scope,attr,value,updated_at,updated_by) VALUES(
  sqlc.arg(level), sqlc.arg(scope), sqlc.arg(attr), sqlc.arg(value),
  sqlc.arg(updated_at), sqlc.arg(updated_by))
ON CONFLICT(level,scope,attr) DO UPDATE SET
  value=excluded.value, updated_at=excluded.updated_at, updated_by=excluded.updated_by;

-- name: DeleteCharterValue :exec
DELETE FROM charter_values
WHERE level = sqlc.arg(level) AND scope = sqlc.arg(scope) AND attr = sqlc.arg(attr);

-- name: DeleteLegacyCharterValues :exec
DELETE FROM charter_values
WHERE level = sqlc.arg(level) AND scope = sqlc.arg(scope)
  AND attr IN ('accepts','refuses','rules');

-- name: VisibleProjects :many
SELECT name FROM projects WHERE graph_excluded<>1
UNION SELECT scope FROM charter_values WHERE level='repo' AND value<>''
UNION SELECT source FROM graph_edges WHERE kind<>'reports_to'
UNION SELECT target FROM graph_edges WHERE kind<>'reports_to'
UNION SELECT repo_project FROM sessions
  WHERE archived_at=0 AND repo_project<>'' AND (online=1 OR last_seen>=sqlc.arg(seen_since));

-- name: SessionIdentity :one
SELECT CAST(COALESCE(s.repo_id,NULLIF(s.repo_project,''),s.announced_project) AS TEXT) AS repo,
  COALESCE(s.agent_id,'') AS agent, s.harness, s.worker
FROM sessions s WHERE s.id = sqlc.arg(id);

-- name: SessionPeerTrust :one
SELECT peer_trust FROM sessions WHERE id = sqlc.arg(id);

-- name: SessionsNamed :many
SELECT s.id, COALESCE(s.agent_id,'') AS agent_id, s.online, s.worker, s.harness,
  COALESCE(n.hostname,'-') AS hostname, s.cwd
FROM sessions s LEFT JOIN nodes n ON n.id=s.node_id
WHERE s.name = sqlc.arg(name) AND s.archived_at=0 AND s.replaced_by='';

-- name: NewestSessionOfAgent :one
SELECT s.id FROM sessions s
WHERE s.agent_id = CAST(sqlc.arg(agent) AS TEXT) AND s.worker='' AND s.archived_at=0 AND s.replaced_by=''
  AND s.harness NOT IN ('owner','cto')
ORDER BY s.last_seen DESC, s.id LIMIT 1;

-- name: SessionLimit :one
SELECT s.limited_until, s.limited_reason,
  COALESCE(NULLIF(s.name,''),s.id) AS name
FROM sessions s WHERE s.id = sqlc.arg(id);

-- name: SessionAgentAndWorker :one
SELECT COALESCE(agent_id,'') AS agent_id, worker FROM sessions
WHERE id = sqlc.arg(id) AND node_id = sqlc.arg(node_id) AND archived_at=0;

-- name: ScopeNote :one
SELECT note, set_by, set_at FROM node_scopes
WHERE node = sqlc.arg(node) AND kind = sqlc.arg(kind) AND over_ref = sqlc.arg(over_ref);

-- name: PutScope :exec
INSERT INTO node_scopes(node,kind,over_ref,note,set_by,set_at)
VALUES(sqlc.arg(node), sqlc.arg(kind), sqlc.arg(over_ref), sqlc.arg(note), sqlc.arg(set_by), sqlc.arg(set_at))
ON CONFLICT(node,kind,over_ref) DO UPDATE SET
  note=excluded.note, set_by=excluded.set_by, set_at=excluded.set_at;

-- name: DeleteScope :exec
DELETE FROM node_scopes
WHERE node = sqlc.arg(node) AND kind = sqlc.arg(kind) AND over_ref = sqlc.arg(over_ref);

-- name: NodeScopes :many
SELECT node,kind,over_ref,note,set_by,set_at FROM node_scopes
WHERE node = sqlc.arg(node)
ORDER BY node,kind,over_ref;

-- name: AllScopes :many
SELECT node,kind,over_ref,note,set_by,set_at FROM node_scopes
ORDER BY node,kind,over_ref;

-- name: RepoMemberNames :many
SELECT DISTINCT a.display_name FROM sessions x JOIN agents a ON a.id=x.agent_id
WHERE x.repo_id = CAST(sqlc.arg(repo_id) AS TEXT) AND x.agent_id <> CAST(sqlc.arg(own_agent) AS TEXT)
  AND a.role<>'merger' AND x.worker='' AND x.archived_at=0
  AND x.harness NOT IN ('owner','cto');

-- name: SessionWorker :one
SELECT worker<>'' AS worker FROM sessions WHERE id = sqlc.arg(id);

-- name: SessionLabels :many
SELECT s.id, COALESCE(s.agent_id,'') AS agent_id, COALESCE(s.repo_id,'') AS repo_id,
  COALESCE(NULLIF(s.name,''),NULLIF(s.title,''),NULLIF(s.repo_project,''),s.announced_project) AS label
FROM sessions s
ORDER BY s.last_seen DESC, s.id;

-- name: RepoAgentCount :one
SELECT COUNT(*) FROM sessions s
WHERE s.repo_id = CAST(sqlc.arg(repo_id) AS TEXT) AND s.online=1 AND s.worker=''
  AND s.harness NOT IN ('owner','cto','bot')
  AND s.id <> COALESCE((SELECT value FROM gateway_state WHERE key='cto_session'),'')
  AND NOT EXISTS(SELECT 1 FROM repos m WHERE m.merger_session=s.id);

-- name: BumpSettingsRevision :exec
INSERT INTO gateway_state(key,value,updated_at)
VALUES('settings_revision', CAST(COALESCE((SELECT CAST(value AS INTEGER) FROM gateway_state WHERE key='settings_revision'),0)+1 AS TEXT), sqlc.arg(updated_at))
ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at;

-- name: SettingsRevision :one
SELECT CAST(value AS INTEGER) AS revision FROM gateway_state WHERE key='settings_revision';
