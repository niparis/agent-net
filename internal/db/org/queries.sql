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

-- Lifecycle writes. A repo is archived, an agent is tombstoned, and neither
-- row is ever deleted (decision 0160).

-- name: CreateRepo :exec
INSERT INTO repos(id,display_name,created_at,updated_at)
VALUES(sqlc.arg(id), sqlc.arg(display_name), sqlc.arg(created_at), sqlc.arg(updated_at));

-- name: CreateAgent :exec
INSERT INTO agents(id,display_name,role,created_at,updated_at)
VALUES(sqlc.arg(id), sqlc.arg(display_name), sqlc.arg(role), sqlc.arg(created_at), sqlc.arg(updated_at));

-- name: RepoArchived :one
SELECT archived<>0 FROM repos WHERE id = sqlc.arg(id);

-- name: AgentTombstoned :one
SELECT tombstone<>0 FROM agents WHERE id = sqlc.arg(id);

-- name: AgentIsBot :one
SELECT EXISTS(SELECT 1 FROM agents WHERE id = sqlc.arg(id) AND role='bot');

-- name: ArchiveRepo :exec
UPDATE repos SET archived=1 WHERE id = sqlc.arg(id);

-- name: UnarchiveRepo :exec
UPDATE repos SET archived=0 WHERE id = sqlc.arg(id);

-- name: SetAgentTombstone :exec
UPDATE agents SET tombstone = sqlc.arg(tombstone), updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id);

-- name: LifecycleEdgeRefs :many
SELECT CAST(source || ' -> ' || target || ' (' || kind || ')' AS TEXT) AS ref
FROM graph_edges
WHERE (source_kind = sqlc.arg(kind) AND source = sqlc.arg(id))
   OR (target_kind = sqlc.arg(kind) AND target = sqlc.arg(id))
ORDER BY source,target,kind;

-- name: LifecycleRepoSessionRefs :many
SELECT id FROM sessions WHERE repo_id = CAST(sqlc.arg(id) AS TEXT) AND online=1 ORDER BY id;

-- name: LifecycleRepoCheckoutRefs :many
SELECT node_id FROM projects WHERE name = sqlc.arg(id) ORDER BY node_id,path;

-- name: LifecycleRepoChangeRefs :many
SELECT id FROM delivery_changes WHERE project = sqlc.arg(id) AND state IN ('open','merged') ORDER BY id;

-- name: LifecycleRepoMergerRefs :many
SELECT CAST(merger_node || ':' || merger_session AS TEXT) AS ref
FROM repos WHERE id = sqlc.arg(id) AND merger_session<>'';

-- name: LifecycleRepoWorkerRefs :many
SELECT ref FROM worker_starts WHERE project = sqlc.arg(id) AND state='open' ORDER BY ref;

-- name: LifecycleRepoLeadRefs :many
SELECT id FROM repos WHERE lead_agent_id = CAST(sqlc.arg(id) AS TEXT) ORDER BY id;

-- name: LifecycleAgentSessionRefs :many
SELECT id FROM sessions WHERE agent_id = CAST(sqlc.arg(id) AS TEXT) AND online=1 ORDER BY id;

-- name: LifecycleAgentTaskRefs :many
SELECT CAST(change_id || ':' || step AS TEXT) AS ref
FROM delivery_step_tasks WHERE owner_node = sqlc.arg(id) ORDER BY change_id,step;

-- name: LifecycleAgentWorkerRefs :many
SELECT ref FROM worker_starts WHERE caller_agent_id = CAST(sqlc.arg(id) AS TEXT) AND state='open' ORDER BY ref;

-- name: RepoLive :one
SELECT EXISTS(SELECT 1 FROM repos WHERE id = sqlc.arg(id) AND archived=0);

-- name: SetNodeGraphRefs :exec
UPDATE nodes SET graph_refs_supported = sqlc.arg(supported) WHERE id = sqlc.arg(id);

-- name: AgentLeadSessions :many
SELECT id, COALESCE(lead_session,'') AS lead_session FROM agents ORDER BY id;

-- name: CharterValuesByLevel :many
SELECT scope, attr, value FROM charter_values WHERE level = sqlc.arg(level);

-- name: TypedEdges :many
SELECT source, target, kind, mode, rule, source_kind, target_kind
FROM graph_edges WHERE kind<>'reports_to'
ORDER BY source_kind,source,target_kind,target,kind;

-- name: GraphEdgesAll :many
SELECT source, target, kind, mode, rule FROM graph_edges
WHERE kind<>'reports_to' ORDER BY source,target,kind;

-- name: EdgeModeRule :one
SELECT mode, rule FROM graph_edges
WHERE source = sqlc.arg(source) AND target = sqlc.arg(target) AND kind = sqlc.arg(kind);

-- name: PutEdge :exec
INSERT INTO graph_edges(source,target,kind,mode,rule) VALUES(
  sqlc.arg(source), sqlc.arg(target), sqlc.arg(kind), sqlc.arg(mode), sqlc.arg(rule))
ON CONFLICT(source,target,kind) DO UPDATE SET mode=excluded.mode,rule=excluded.rule;

-- name: DeleteEdge :exec
DELETE FROM graph_edges
WHERE source = sqlc.arg(source) AND target = sqlc.arg(target) AND kind = sqlc.arg(kind);

-- name: EdgesToTarget :many
SELECT source, mode, rule FROM graph_edges
WHERE target = sqlc.arg(target) AND kind = sqlc.arg(kind) ORDER BY source;

-- name: EdgeOwnerCount :one
SELECT COUNT(*) FROM graph_edges
WHERE target = sqlc.arg(target) AND kind = sqlc.arg(kind) AND source <> sqlc.arg(source);

-- name: NodeEdgeCount :one
SELECT COUNT(*) FROM graph_edges
WHERE (source = sqlc.arg(name) OR target = sqlc.arg(name)) AND kind<>'reports_to';

-- name: ExpireStepNotices :exec
UPDATE messages SET state='expired' WHERE state IN ('stored','dispatched') AND id IN
  (SELECT d.value FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id
   JOIN json_each(t.notices) d
   WHERE c.project = sqlc.arg(project) AND t.step = sqlc.arg(step)
     AND t.for_step = sqlc.arg(for_step) AND t.after_merge = sqlc.arg(after_merge)
     AND t.claimed_by='');

-- name: ReassignStepTasks :exec
UPDATE delivery_step_tasks SET owner_node = sqlc.arg(owner_node), urgent=1
WHERE claimed_by='' AND step = sqlc.arg(step) AND for_step = sqlc.arg(for_step)
  AND after_merge = sqlc.arg(after_merge)
  AND change_id IN (SELECT id FROM delivery_changes WHERE project = sqlc.arg(project));

-- name: LegacySettingValue :one
SELECT value FROM setting_values
WHERE key = sqlc.arg(key) AND level = sqlc.arg(level) AND scope = sqlc.arg(scope) AND item='';

-- name: SessionNodeHarnessWorker :one
SELECT node_id, harness, worker FROM sessions WHERE id = sqlc.arg(id);

-- name: ArchiveSubagent :exec
UPDATE sessions SET online=0, harness_lost=0,
  archived_at=CASE WHEN archived_at=0 THEN sqlc.arg(archived_at) ELSE archived_at END
WHERE id = sqlc.arg(id);

-- name: SessionAgentAndRepo :one
SELECT COALESCE(agent_id,'') AS agent_id, COALESCE(repo_id,'') AS repo_id
FROM sessions WHERE id = sqlc.arg(id);

-- name: SetSessionAgent :exec
UPDATE sessions SET agent_id = sqlc.arg(agent_id) WHERE id = sqlc.arg(id);

-- name: ClaimSessionAgent :exec
UPDATE sessions SET agent_id = sqlc.arg(agent_id) WHERE id = sqlc.arg(id) AND agent_id IS NULL;

-- name: UpsertLiveAgent :exec
INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone)
VALUES(sqlc.arg(id), sqlc.arg(display_name), sqlc.arg(role), sqlc.arg(created_at), sqlc.arg(updated_at),0)
ON CONFLICT(id) DO UPDATE SET tombstone=0, updated_at=excluded.updated_at;

-- name: UpsertMergerAgent :exec
INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone)
VALUES(sqlc.arg(id), sqlc.arg(display_name), 'merger', sqlc.arg(created_at), sqlc.arg(updated_at),0)
ON CONFLICT(id) DO UPDATE SET role='merger',tombstone=0,updated_at=excluded.updated_at;

-- name: AgentLeadSessionLive :one
SELECT lead_session FROM agents WHERE id = sqlc.arg(id) AND tombstone=0;

-- name: ClearRepoLeadsOfAgent :exec
UPDATE repos SET lead_agent_id=NULL WHERE lead_agent_id = CAST(sqlc.arg(agent) AS TEXT);

-- name: DeleteRepoCharterValues :exec
DELETE FROM charter_values WHERE level='repo' AND scope = sqlc.arg(scope);

-- name: TombstoneAgent :exec
UPDATE agents SET tombstone=1, updated_at = sqlc.arg(updated_at) WHERE id = sqlc.arg(id);

-- A Repo's merger registration and the routing edges it owns.

-- name: RepoMergerSession :one
SELECT merger_session FROM repos WHERE id = sqlc.arg(id);

-- name: RegisterRepoMerger :exec
INSERT INTO repos(id,display_name,created_at,updated_at,merger_node,merger_session)
VALUES(sqlc.arg(id), sqlc.arg(display_name), sqlc.arg(created_at), sqlc.arg(updated_at), sqlc.arg(merger_node), sqlc.arg(merger_session))
ON CONFLICT(id) DO UPDATE SET merger_node=excluded.merger_node,merger_session=excluded.merger_session;

-- name: SetRepoMerger :exec
UPDATE repos SET merger_node = sqlc.arg(merger_node), merger_session = sqlc.arg(merger_session) WHERE id = sqlc.arg(id);

-- name: ClearRepoMerger :exec
UPDATE repos SET merger_session='',merger_node='' WHERE id = sqlc.arg(id);

-- name: RegisteredMergerCount :one
SELECT COUNT(*) FROM repos WHERE merger_session<>'';

-- name: ProjectMergers :many
SELECT id,merger_node,merger_session FROM repos WHERE id = sqlc.arg(id) AND merger_session<>'';

-- name: SessionRunsMerger :one
SELECT EXISTS(SELECT 1 FROM repos WHERE merger_session = sqlc.arg(session)) AS merger;

-- name: DeleteTargetEdges :exec
DELETE FROM graph_edges WHERE target = sqlc.arg(target) AND kind = sqlc.arg(kind);

-- name: MergerStepEdges :many
SELECT source,kind,mode,rule FROM graph_edges
WHERE target = sqlc.arg(target) AND source='/delivery/merger' AND kind<>'accepts';

-- name: MergerRoutingEdges :many
SELECT source,target,kind,mode,rule,source_kind,target_kind FROM graph_edges
WHERE target = sqlc.arg(target) AND source IN ('/delivery/merger','/delivery/caller') AND kind<>'accepts';

-- name: DeleteMergerRoutingEdges :exec
DELETE FROM graph_edges
WHERE target = sqlc.arg(target) AND source IN ('/delivery/merger','/delivery/caller') AND kind<>'accepts';

-- name: RestoreEdge :exec
INSERT INTO graph_edges(source,target,kind,mode,rule,source_kind,target_kind) VALUES(
  sqlc.arg(source), sqlc.arg(target), sqlc.arg(kind), sqlc.arg(mode), sqlc.arg(rule), sqlc.arg(source_kind), sqlc.arg(target_kind));

-- A named bot app's node. Its name is the first one it was made with.

-- name: InsertBotAgent :exec
INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone)
VALUES(sqlc.arg(id), sqlc.arg(display_name), 'bot', sqlc.arg(created_at), sqlc.arg(updated_at),0)
ON CONFLICT(id) DO NOTHING;

-- A session that replaces another takes its merger and lead seats. The merger
-- seat moves only when the replacer merges no other repo.

-- name: AssignableAgentExists :one
SELECT EXISTS(SELECT 1 FROM agents WHERE id=sqlc.arg(id) AND tombstone=0 AND role NOT IN ('cto','bot')) AS assignable;

-- name: MoveRepoMerger :exec
UPDATE repos SET merger_session=sqlc.arg(new_session)
WHERE repos.merger_session=sqlc.arg(old_session) AND NOT EXISTS (SELECT 1 FROM repos other WHERE other.merger_session=sqlc.arg(new_session));

-- name: MoveAgentLeads :execrows
UPDATE agents SET lead_session=sqlc.arg(new_session) WHERE lead_session=sqlc.arg(old_session);
