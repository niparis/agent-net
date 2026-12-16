-- name: SettingValues :many
SELECT key,level,scope,item,value FROM setting_values ORDER BY key,level,scope,item;

-- name: UpsertSettingValue :exec
INSERT INTO setting_values(key,level,scope,item,value,revision) VALUES(?,?,?,?,?,?)
ON CONFLICT(key,level,scope,item) DO UPDATE SET value=excluded.value,revision=excluded.revision;

-- name: DeleteSettingValue :exec
DELETE FROM setting_values WHERE key=? AND level=? AND scope=? AND item=?;

-- name: RepoSettingValues :many
SELECT key,item,value FROM setting_values WHERE level='repo' AND scope=? ORDER BY key,item;

-- name: DeleteRepoSettingValue :exec
DELETE FROM setting_values WHERE key=? AND level='repo' AND scope=? AND item=?;

-- name: NetworkOwnerValue :one
SELECT value FROM setting_values WHERE key=? AND level='network' AND scope='network' AND item='';

-- name: FoldedRepoLeads :many
SELECT id, COALESCE(lead_agent_id,'') AS lead_agent_id FROM repos
WHERE COALESCE(lead_agent_id,'')<>'' ORDER BY id;

-- name: DeliveryGraphEdges :many
SELECT target,kind,source FROM graph_edges
WHERE kind IN ('accepts','reviews','tests','tests_after_merge','merges','releases','verifies')
ORDER BY target,kind,source;

-- name: AgentLiveCount :one
SELECT COUNT(*) FROM agents WHERE id=? AND tombstone=0;

-- name: NodeLiveCount :one
SELECT COUNT(*) FROM nodes WHERE id=? AND removed=0;
