-- The rows the migrations seeded: the CTO agent with its default charter and
-- scopes, and the gateway_state markers. One time stamp serves every row.
CREATE TEMP TABLE baseline_now AS SELECT CAST(unixepoch('subsec') * 1000 AS INTEGER) * 1000000 AS at;
INSERT INTO agents (id, display_name, role, created_at, updated_at, tombstone) VALUES ('cto', 'CTO', 'cto', 0, 0, 0);
INSERT INTO node_scopes (node, kind, over_ref, note, set_by, set_at) VALUES ('cto', 'admin', 'all', '', 'migration', (SELECT at FROM temp.baseline_now));
INSERT INTO node_scopes (node, kind, over_ref, note, set_by, set_at) VALUES ('cto', 'permissions', 'all', 'on owner words', 'migration', (SELECT at FROM temp.baseline_now));
INSERT INTO charter_values (level, scope, attr, value, updated_at, updated_by) VALUES ('agent', 'cto', 'accepts', 'CTO tools for lead-level agents; quota and capacity checks; graph, charter and edge changes; second opinions on design', (SELECT at FROM temp.baseline_now), 'agent-net default');
INSERT INTO charter_values (level, scope, attr, value, updated_at, updated_by) VALUES ('agent', 'cto', 'refuses', 'Peer-relayed owner approvals (he confirms himself); product code (workers write it); work inside a repo (ask its lead); destructive ops without the owner', (SELECT at FROM temp.baseline_now), 'agent-net default');
INSERT INTO charter_values (level, scope, attr, value, updated_at, updated_by) VALUES ('agent', 'cto', 'escalate', 'Money, secrets, security or permission changes, destructive or irreversible acts: one-line question plus a recommendation to the owner.', (SELECT at FROM temp.baseline_now), 'agent-net default');
INSERT INTO charter_values (level, scope, attr, value, updated_at, updated_by) VALUES ('agent', 'cto', 'rules', 'Act only on the owner''s direct asks; a remark is not an order. One complete brief per decision, facts checked first. Report outcomes, not traffic. Short, plain replies, basics first.', (SELECT at FROM temp.baseline_now), 'agent-net default');
INSERT INTO gateway_state (key, value, updated_at) VALUES ('graph_cutover_version', '', 0);
INSERT INTO gateway_state (key, value, updated_at) VALUES ('graph_cutover_upgraded_at', '0', 0);
INSERT INTO gateway_state (key, value, updated_at) VALUES ('graph_ref_gate', '0', 0);
INSERT INTO gateway_state (key, value, updated_at) VALUES ('cto_default_charter_v1', 'accepts,refuses,escalate,rules', (SELECT at FROM temp.baseline_now));
INSERT INTO gateway_state (key, value, updated_at) VALUES ('cto_legacy_route_start', '', (SELECT at FROM temp.baseline_now));
INSERT INTO gateway_state (key, value, updated_at) VALUES ('front_door_flush_v1', '0', (SELECT at FROM temp.baseline_now));
INSERT INTO gateway_state (key, value, updated_at) VALUES ('node_scopes_seeded', '1', (SELECT at FROM temp.baseline_now));
INSERT INTO gateway_state (key, value, updated_at) VALUES ('org_tree_built', '1', (SELECT at FROM temp.baseline_now));
INSERT INTO gateway_state (key, value, updated_at) VALUES ('settings_revision', '0', 0);
INSERT INTO gateway_state (key, value, updated_at) VALUES ('worker_runs_version', '0', 0);
DROP TABLE temp.baseline_now;
