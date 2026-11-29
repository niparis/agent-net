-- The gateway schema at version 261, the last version of v0.5.185.
-- v0.6 squashed migrations 1 to 261 into this file (decision 0202).
-- It is the exact schema those migrations made, statement by statement in
-- the order SQLite keeps them, and the rows they seeded. Never edit it: a
-- change to the schema is a new migration at the end of migrations in
-- store.go. TestBaselineSchemaIsLocked holds its hash.
CREATE TABLE nodes (
	id TEXT PRIMARY KEY, hostname TEXT NOT NULL, os TEXT NOT NULL,
	token_hash TEXT NOT NULL UNIQUE, created_at INTEGER NOT NULL, version TEXT NOT NULL DEFAULT '', seen_at INTEGER NOT NULL DEFAULT 0, harnesses TEXT NOT NULL DEFAULT 'null', harnesses_at INTEGER NOT NULL DEFAULT 0, launch INTEGER NOT NULL DEFAULT -1, reported_hostname TEXT NOT NULL DEFAULT '', display_name TEXT NOT NULL DEFAULT '', removed INTEGER NOT NULL DEFAULT 0, pending_token_hash TEXT NOT NULL DEFAULT '', health_report TEXT NOT NULL DEFAULT '', health_reported_at INTEGER NOT NULL DEFAULT 0, tailscale_ip TEXT NOT NULL DEFAULT '', tailscale_updated_at INTEGER NOT NULL DEFAULT 0, time_zone TEXT NOT NULL DEFAULT '', time_zone_updated_at INTEGER NOT NULL DEFAULT 0, silence_dropped_at INTEGER NOT NULL DEFAULT 0, silence_asleep_from INTEGER NOT NULL DEFAULT 0, silence_asleep_to INTEGER NOT NULL DEFAULT 0, silence_silent_at INTEGER NOT NULL DEFAULT 0, graph_refs_supported INTEGER NOT NULL DEFAULT 0, state TEXT NOT NULL DEFAULT 'enrolled', code_hash TEXT NOT NULL DEFAULT '', expires_at INTEGER NOT NULL DEFAULT 0, used_at INTEGER NOT NULL DEFAULT 0);
CREATE TABLE sessions (
	id TEXT PRIMARY KEY, node_id TEXT NOT NULL, harness TEXT NOT NULL, native_id TEXT NOT NULL,
	name TEXT NOT NULL DEFAULT '', cwd TEXT NOT NULL DEFAULT '', pid INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL DEFAULT 'unknown', delivery TEXT NOT NULL DEFAULT '',
	last_seen INTEGER NOT NULL, online INTEGER NOT NULL DEFAULT 0, repo_root TEXT NOT NULL DEFAULT '', repo_project TEXT NOT NULL DEFAULT '', repo_remote TEXT NOT NULL DEFAULT '', repo_branch TEXT NOT NULL DEFAULT '', repo_worktree TEXT NOT NULL DEFAULT '', mode TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '', worker TEXT NOT NULL DEFAULT '', repo_description TEXT NOT NULL DEFAULT '', peer_trust INTEGER NOT NULL DEFAULT 0, delegation TEXT NOT NULL DEFAULT '', worker_started INTEGER NOT NULL DEFAULT 0, tools_version TEXT NOT NULL DEFAULT '', tools_old INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL DEFAULT 0, waiting TEXT NOT NULL DEFAULT '', title TEXT NOT NULL DEFAULT '', graph_excluded INTEGER NOT NULL DEFAULT 0, last_active INTEGER NOT NULL DEFAULT 0, no_project INTEGER NOT NULL DEFAULT 0, worker_title TEXT NOT NULL DEFAULT '', worker_run_active INTEGER NOT NULL DEFAULT 1, agent_id TEXT REFERENCES agents(id), repo_id TEXT REFERENCES repos(id), worker_run_generation INTEGER NOT NULL DEFAULT 0, harness_activity INTEGER NOT NULL DEFAULT 0, harness_lost INTEGER NOT NULL DEFAULT 0, archived_at INTEGER NOT NULL DEFAULT 0, owner_used_at INTEGER NOT NULL DEFAULT 0, owner_uses INTEGER NOT NULL DEFAULT 0, pinned_at INTEGER NOT NULL DEFAULT 0, closed_at INTEGER NOT NULL DEFAULT 0, idle_compacted_at INTEGER NOT NULL DEFAULT 0, limited_until INTEGER NOT NULL DEFAULT 0, limited_reason TEXT NOT NULL DEFAULT '', worker_retained INTEGER NOT NULL DEFAULT 0, busy_since INTEGER NOT NULL DEFAULT 0, replaced_by TEXT NOT NULL DEFAULT '', last_compacted_reason TEXT NOT NULL DEFAULT '', owner_typed_at INTEGER NOT NULL DEFAULT 0, started_by TEXT NOT NULL DEFAULT 'owner', turn_error TEXT NOT NULL DEFAULT '', turn_error_at INTEGER NOT NULL DEFAULT 0, owner_prompt TEXT NOT NULL DEFAULT '', owner_prompt_at INTEGER NOT NULL DEFAULT 0, function TEXT NOT NULL DEFAULT '', capabilities TEXT NOT NULL DEFAULT '[]', task TEXT NOT NULL DEFAULT '', expertise TEXT NOT NULL DEFAULT '', task_started INTEGER NOT NULL DEFAULT 0, announced_at INTEGER NOT NULL DEFAULT 0, name_fixed INTEGER NOT NULL DEFAULT 0, announced_project TEXT NOT NULL DEFAULT '', check_active INTEGER NOT NULL DEFAULT 0, check_waiting INTEGER NOT NULL DEFAULT 0, check_more INTEGER NOT NULL DEFAULT 0, check_open INTEGER NOT NULL DEFAULT 0, check_msgs INTEGER NOT NULL DEFAULT 0, check_day TEXT NOT NULL DEFAULT '', check_day_count INTEGER NOT NULL DEFAULT 0, check_task_hash TEXT NOT NULL DEFAULT '', check_announced_at INTEGER NOT NULL DEFAULT 0, check_fingerprint TEXT NOT NULL DEFAULT '', wake_day TEXT NOT NULL DEFAULT '', wake_day_count INTEGER NOT NULL DEFAULT 0, wake_streak INTEGER NOT NULL DEFAULT 0, wake_open INTEGER NOT NULL DEFAULT 0, wake_msgs INTEGER NOT NULL DEFAULT 0, wake_failed_at INTEGER NOT NULL DEFAULT 0, wake_failed_reason TEXT NOT NULL DEFAULT '', wake_attempted_at INTEGER NOT NULL DEFAULT 0, rate_offered_at INTEGER NOT NULL DEFAULT 0, rate_asked INTEGER NOT NULL DEFAULT 0, requested_model TEXT NOT NULL DEFAULT '', stood_down TEXT NOT NULL DEFAULT '', stood_down_for TEXT NOT NULL DEFAULT '', stalled_since INTEGER NOT NULL DEFAULT 0, stall_asked_for INTEGER NOT NULL DEFAULT 0, stall_asked_at INTEGER NOT NULL DEFAULT 0, worker_stopped_at INTEGER NOT NULL DEFAULT 0, worker_stop_pending INTEGER NOT NULL DEFAULT 0,
	UNIQUE (node_id, harness, native_id));
CREATE TABLE messages (
	id TEXT PRIMARY KEY, conversation_id TEXT NOT NULL, parent_id TEXT NOT NULL DEFAULT '',
	sender TEXT NOT NULL, recipient TEXT NOT NULL, type TEXT NOT NULL, body TEXT NOT NULL,
	hop INTEGER NOT NULL, idem_key TEXT NOT NULL, created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL, state TEXT NOT NULL, sender_cto INTEGER NOT NULL DEFAULT 0, owner_approved INTEGER NOT NULL DEFAULT 0, approval_note TEXT NOT NULL DEFAULT '', reminded INTEGER NOT NULL DEFAULT 0, worker_task INTEGER, handed_off_by TEXT NOT NULL DEFAULT '', is_order INTEGER NOT NULL DEFAULT 0, urgent INTEGER NOT NULL DEFAULT 0, held_for_busy INTEGER NOT NULL DEFAULT 0, held_at INTEGER NOT NULL DEFAULT 0, batch_id TEXT NOT NULL DEFAULT '', batch_json TEXT NOT NULL DEFAULT '', withdrawn_at INTEGER NOT NULL DEFAULT 0, pair_gid TEXT NOT NULL DEFAULT '', worker_lifecycle INTEGER NOT NULL DEFAULT 0, blocked INTEGER NOT NULL DEFAULT 0, worker_side TEXT NOT NULL DEFAULT '', hold_kind TEXT NOT NULL DEFAULT '', hold_until INTEGER NOT NULL DEFAULT 0, files TEXT NOT NULL DEFAULT '', progress INTEGER NOT NULL DEFAULT 0, progress_until INTEGER NOT NULL DEFAULT 0, owner_prompt TEXT NOT NULL DEFAULT '', redirect_note TEXT NOT NULL DEFAULT '',
	UNIQUE (sender, idem_key));
CREATE INDEX messages_conv ON messages (conversation_id);
CREATE INDEX messages_state ON messages (state);
CREATE TABLE deliveries (
	id INTEGER PRIMARY KEY AUTOINCREMENT, message_id TEXT NOT NULL, state TEXT NOT NULL,
	detail TEXT NOT NULL DEFAULT '', at INTEGER NOT NULL);
CREATE TABLE events (
	id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, kind TEXT NOT NULL,
	node_id TEXT NOT NULL DEFAULT '', session_id TEXT NOT NULL DEFAULT '',
	message_id TEXT NOT NULL DEFAULT '', detail TEXT NOT NULL DEFAULT '');
CREATE TABLE mcp_servers (
	name TEXT PRIMARY KEY, node_id TEXT NOT NULL, spec TEXT NOT NULL,
	enabled INTEGER NOT NULL DEFAULT 1,
	added_by_node TEXT NOT NULL DEFAULT '', added_by_session TEXT NOT NULL DEFAULT '',
	added_by_harness TEXT NOT NULL DEFAULT '', added_at INTEGER NOT NULL,
	health TEXT NOT NULL DEFAULT 'unknown', health_detail TEXT NOT NULL DEFAULT '',
	health_at INTEGER NOT NULL DEFAULT 0, tools TEXT NOT NULL DEFAULT '[]');
CREATE INDEX events_at ON events (at);
CREATE INDEX events_kind ON events (kind);
CREATE INDEX messages_created ON messages (created_at);
CREATE INDEX deliveries_at ON deliveries (at);
CREATE INDEX sessions_seen ON sessions (online, last_seen);
CREATE TABLE projects (
	node_id TEXT NOT NULL, path TEXT NOT NULL, name TEXT NOT NULL,
	remote TEXT NOT NULL DEFAULT '', default_branch TEXT NOT NULL DEFAULT '',
	added_by_session TEXT NOT NULL DEFAULT '', added_by_harness TEXT NOT NULL DEFAULT '',
	added_at INTEGER NOT NULL, checked_at INTEGER NOT NULL, graph_excluded INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (node_id, path));
CREATE TABLE model_failures (
	node_id TEXT NOT NULL, harness TEXT NOT NULL, model TEXT NOT NULL, at INTEGER NOT NULL, auth_at INTEGER NOT NULL DEFAULT 0, success_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (node_id, harness, model));
CREATE TABLE graph_edges (source TEXT NOT NULL, target TEXT NOT NULL, kind TEXT NOT NULL, mode TEXT NOT NULL, rule TEXT NOT NULL, source_kind TEXT NOT NULL DEFAULT '', target_kind TEXT NOT NULL DEFAULT '', PRIMARY KEY(source, target, kind));
CREATE TABLE graph_history (id INTEGER PRIMARY KEY AUTOINCREMENT, type TEXT NOT NULL, node TEXT NOT NULL, attr TEXT NOT NULL, old_value TEXT NOT NULL, new_value TEXT NOT NULL, at INTEGER NOT NULL, actor TEXT NOT NULL, source_kind TEXT NOT NULL DEFAULT '', target_kind TEXT NOT NULL DEFAULT '');
CREATE INDEX graph_history_node ON graph_history(node, id);
CREATE TABLE graph_outcomes (source TEXT NOT NULL, target TEXT NOT NULL, message_id TEXT NOT NULL, reply_id TEXT NOT NULL PRIMARY KEY, outcome TEXT NOT NULL, reason TEXT NOT NULL, redirect_to TEXT NOT NULL, recommendation TEXT NOT NULL, at INTEGER NOT NULL, resolution TEXT NOT NULL DEFAULT '', overruled INTEGER NOT NULL DEFAULT 0, overrule_message_id TEXT NOT NULL DEFAULT '');
CREATE INDEX graph_outcomes_edge ON graph_outcomes(source, target, at);
CREATE TABLE worker_runs (
  id INTEGER PRIMARY KEY AUTOINCREMENT, node_id TEXT NOT NULL, session_id TEXT NOT NULL DEFAULT '',
  harness TEXT NOT NULL, model TEXT NOT NULL DEFAULT '', outcome TEXT NOT NULL,
  started_at INTEGER NOT NULL DEFAULT 0, ended_at INTEGER NOT NULL, run_seconds INTEGER NOT NULL DEFAULT 0, continue_count INTEGER NOT NULL DEFAULT 0, fix_count INTEGER NOT NULL DEFAULT 0, caller TEXT NOT NULL DEFAULT '', difficulty TEXT NOT NULL DEFAULT '', counters_known INTEGER NOT NULL DEFAULT 0, touches TEXT NOT NULL DEFAULT '', difficulty_used TEXT NOT NULL DEFAULT '', auto_continue_count INTEGER NOT NULL DEFAULT 0, task_id TEXT NOT NULL DEFAULT '', midrun_count INTEGER NOT NULL DEFAULT 0, caller_session_id TEXT NOT NULL DEFAULT '', caller_agent_id TEXT REFERENCES agents(id), files_changed INTEGER, lines_changed INTEGER, worker_complete INTEGER, early_quit INTEGER NOT NULL DEFAULT 0, struggle_failed INTEGER NOT NULL DEFAULT 0, struggle_repeats INTEGER NOT NULL DEFAULT 0, struggle_retries INTEGER NOT NULL DEFAULT 0, struggle_exploration INTEGER NOT NULL DEFAULT 0, struggle_env INTEGER NOT NULL DEFAULT 0, struggle_top TEXT NOT NULL DEFAULT '', struggle_trace TEXT NOT NULL DEFAULT '', struggle_capped INTEGER NOT NULL DEFAULT 0, cause TEXT NOT NULL DEFAULT '', usage_in REAL NOT NULL DEFAULT 0, usage_out REAL NOT NULL DEFAULT 0, usage_reasoning REAL NOT NULL DEFAULT 0, usage_cache_read REAL NOT NULL DEFAULT 0, usage_cache_write REAL NOT NULL DEFAULT 0, cost_usd REAL, run_generation INTEGER NOT NULL DEFAULT 0, proof_unavailable TEXT NOT NULL DEFAULT '', offered_at INTEGER NOT NULL DEFAULT 0, rate_asked INTEGER NOT NULL DEFAULT 0);
CREATE INDEX worker_runs_node ON worker_runs (node_id, harness, model, ended_at);
CREATE INDEX worker_runs_at ON worker_runs (ended_at);
CREATE TABLE playbook (
  subject_kind TEXT NOT NULL, subject TEXT NOT NULL, harness TEXT NOT NULL DEFAULT '',
  note TEXT NOT NULL, source TEXT NOT NULL DEFAULT 'owner', support INTEGER NOT NULL DEFAULT 0,
  track_line TEXT NOT NULL DEFAULT '', pinned INTEGER NOT NULL DEFAULT 0,
  stale INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
  PRIMARY KEY (subject_kind, subject, harness));
CREATE INDEX worker_runs_caller ON worker_runs (caller, difficulty, ended_at);
CREATE TABLE worker_ratings (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id INTEGER NOT NULL DEFAULT 0,
  session_id TEXT NOT NULL UNIQUE,
  caller TEXT NOT NULL DEFAULT '',
  rater_model TEXT NOT NULL DEFAULT '',
  score INTEGER NOT NULL CHECK(score BETWEEN 1 AND 5),
  note TEXT NOT NULL DEFAULT '',
  at INTEGER NOT NULL);
CREATE INDEX messages_sender ON messages (sender, created_at);
CREATE INDEX messages_recipient ON messages (recipient, created_at);
CREATE TABLE worker_defects (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id INTEGER NOT NULL DEFAULT 0,
  session_id TEXT NOT NULL,
  caller TEXT NOT NULL DEFAULT '',
  rater_model TEXT NOT NULL DEFAULT '',
  note TEXT NOT NULL DEFAULT '',
  at INTEGER NOT NULL, severity INTEGER NOT NULL DEFAULT 1, cause TEXT NOT NULL DEFAULT '', escape_phase TEXT NOT NULL DEFAULT '', auto_change_id TEXT, auto_kind TEXT, auto_revision INTEGER, blame TEXT NOT NULL DEFAULT 'worker');
CREATE INDEX worker_defects_session ON worker_defects (session_id, at);
CREATE TABLE apps (
 id TEXT PRIMARY KEY, name TEXT NOT NULL,
 kind TEXT NOT NULL CHECK (kind IN ('owner_app', 'bot')),
 client_id TEXT NOT NULL, client_name TEXT NOT NULL,
 redirect_uris TEXT NOT NULL DEFAULT '[]',
 created_at INTEGER NOT NULL, last_used_at INTEGER, revoked_at INTEGER,
 grants TEXT NOT NULL DEFAULT '[]', grant_types TEXT NOT NULL DEFAULT '[]', response_types TEXT NOT NULL DEFAULT '[]', token_endpoint_auth_method TEXT NOT NULL DEFAULT 'none', source TEXT NOT NULL DEFAULT '', state TEXT NOT NULL DEFAULT 'approved' CHECK (state IN ('registered','approved')));
CREATE TABLE app_tokens (
 hash TEXT PRIMARY KEY, app_id TEXT NOT NULL REFERENCES apps(id),
 type TEXT NOT NULL CHECK (type IN ('access', 'refresh')),
 expires_at INTEGER NOT NULL, created_at INTEGER NOT NULL, family_id TEXT NOT NULL DEFAULT '', used_at INTEGER, purpose TEXT NOT NULL DEFAULT 'oauth' CHECK (purpose IN ('oauth','phone')));
CREATE INDEX app_tokens_app ON app_tokens (app_id);
CREATE INDEX app_tokens_expiry ON app_tokens (expires_at);
CREATE TABLE oauth_pending (
 id TEXT PRIMARY KEY, user_code TEXT NOT NULL, client_id TEXT NOT NULL,
 redirect_uri TEXT NOT NULL, code_challenge TEXT NOT NULL, state TEXT NOT NULL,
 resource TEXT NOT NULL, created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL,
 status TEXT NOT NULL CHECK (status IN ('pending', 'approved', 'refused')),
 app_id TEXT NOT NULL DEFAULT '', approved_at INTEGER, browser_hash TEXT NOT NULL DEFAULT '', browser_expires_at INTEGER NOT NULL DEFAULT 0, source TEXT NOT NULL DEFAULT '');
CREATE UNIQUE INDEX oauth_pending_user_code ON oauth_pending (user_code) WHERE status = 'pending';
CREATE INDEX oauth_pending_reuse ON oauth_pending (client_id, redirect_uri, approved_at);
CREATE TABLE oauth_codes (
 hash TEXT PRIMARY KEY, pending_id TEXT NOT NULL, app_id TEXT NOT NULL,
 client_id TEXT NOT NULL, redirect_uri TEXT NOT NULL, code_challenge TEXT NOT NULL,
 expires_at INTEGER NOT NULL, used_at INTEGER, retry_code TEXT NOT NULL DEFAULT '');
CREATE INDEX oauth_codes_pending ON oauth_codes (pending_id);
CREATE INDEX app_tokens_family ON app_tokens(family_id);
CREATE INDEX oauth_pending_source ON oauth_pending(source,status,created_at);
CREATE TABLE worker_assessments (
 run_id TEXT PRIMARY KEY, session_id TEXT NOT NULL, started_at INTEGER NOT NULL,
 assessed_at INTEGER NOT NULL, reasoning INTEGER NOT NULL, scope INTEGER NOT NULL,
 coupling INTEGER NOT NULL, uncertainty INTEGER NOT NULL, verification INTEGER NOT NULL,
 risk INTEGER NOT NULL, d REAL NOT NULL, label TEXT NOT NULL, bottleneck TEXT NOT NULL,
 confidence TEXT NOT NULL, rules_version TEXT NOT NULL, judge_harness TEXT NOT NULL,
 judge_model TEXT NOT NULL, reasons TEXT NOT NULL, picker_label TEXT NOT NULL, error TEXT NOT NULL, picker_note TEXT NOT NULL DEFAULT '');
CREATE INDEX worker_assessments_session ON worker_assessments(session_id, started_at DESC);
CREATE INDEX deliveries_message_state ON deliveries(message_id, state, id);
CREATE TRIGGER removed_node_session_insert BEFORE INSERT ON sessions
 WHEN EXISTS(SELECT 1 FROM nodes WHERE id=NEW.node_id AND removed=1)
 BEGIN SELECT RAISE(ABORT,'machine was removed from the network'); END;
CREATE TRIGGER removed_node_session_online BEFORE UPDATE OF online ON sessions
 WHEN NEW.online=1 AND EXISTS(SELECT 1 FROM nodes WHERE id=NEW.node_id AND removed=1)
 BEGIN SELECT RAISE(ABORT,'machine was removed from the network'); END;
CREATE TABLE transfers (
 id TEXT PRIMARY KEY,
 sender TEXT NOT NULL,
 receiver TEXT NOT NULL,
 name TEXT NOT NULL DEFAULT '',
 size INTEGER NOT NULL,
 sha256 TEXT NOT NULL,
 part_size INTEGER NOT NULL,
 parts INTEGER NOT NULL,
 created_at INTEGER NOT NULL,
 expires_at INTEGER NOT NULL,
 finished_at INTEGER NOT NULL DEFAULT 0, parts_received TEXT NOT NULL DEFAULT '[]');
CREATE INDEX transfers_sender ON transfers(sender);
CREATE INDEX transfers_receiver ON transfers(receiver);
CREATE INDEX transfers_expires ON transfers(expires_at);
CREATE TABLE delivery_retries (message_id TEXT PRIMARY KEY, attempts INTEGER NOT NULL, next_at INTEGER NOT NULL);
CREATE TABLE setting_values (
 key TEXT NOT NULL, level TEXT NOT NULL CHECK (level IN ('network', 'team', 'repo', 'agent')),
 scope TEXT NOT NULL, item TEXT NOT NULL DEFAULT '', value TEXT NOT NULL CHECK (json_valid(value)),
 revision INTEGER NOT NULL, PRIMARY KEY (key, level, scope, item),
 CHECK (level <> 'network' OR scope = 'network'));
CREATE TABLE setting_history (
 revision INTEGER NOT NULL, seq INTEGER NOT NULL, key TEXT NOT NULL, level TEXT NOT NULL,
 scope TEXT NOT NULL, item TEXT NOT NULL DEFAULT '', old_value TEXT, new_value TEXT,
 actor TEXT NOT NULL, reason TEXT NOT NULL,
 cause TEXT NOT NULL CHECK (cause IN ('write', 'parent', 'undo', 'release', 'cutover')),
 undo_of INTEGER, at INTEGER NOT NULL, PRIMARY KEY (revision, seq),
 CHECK (old_value IS NOT NULL OR new_value IS NOT NULL));
CREATE TRIGGER setting_history_no_update BEFORE UPDATE ON setting_history
BEGIN SELECT RAISE(ABORT, 'setting history is append-only'); END;
CREATE TRIGGER setting_history_no_delete BEFORE DELETE ON setting_history
BEGIN SELECT RAISE(ABORT, 'setting history is append-only'); END;
CREATE TABLE delivery_changes (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE,
 project TEXT NOT NULL, machine TEXT NOT NULL DEFAULT '', branch TEXT NOT NULL,
 target_branch TEXT NOT NULL DEFAULT '', base_commit TEXT NOT NULL DEFAULT '',
 head_commit TEXT NOT NULL, uncommitted INTEGER NOT NULL DEFAULT 0,
 revision INTEGER NOT NULL CHECK (revision >= 1),
 origin TEXT NOT NULL CHECK (json_valid(origin)), caller TEXT NOT NULL DEFAULT '',
 title TEXT NOT NULL DEFAULT '', difficulty TEXT NOT NULL DEFAULT '',
 state TEXT NOT NULL CHECK (state IN ('open', 'merged', 'done', 'stopped')),
 merged_commit TEXT NOT NULL DEFAULT '',
 created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL DEFAULT 0, risk INTEGER NOT NULL DEFAULT 0, sensitive_path TEXT NOT NULL DEFAULT '', done TEXT NOT NULL DEFAULT '[]');
CREATE UNIQUE INDEX delivery_changes_open_branch ON delivery_changes(project, branch) WHERE state = 'open';
CREATE INDEX delivery_changes_project ON delivery_changes(project, seq);
CREATE TABLE delivery_revisions (
 change_id TEXT NOT NULL, number INTEGER NOT NULL CHECK (number >= 1),
 branch TEXT NOT NULL, commit_hash TEXT NOT NULL, uncommitted INTEGER NOT NULL DEFAULT 0,
 at INTEGER NOT NULL, diff_stat TEXT NOT NULL DEFAULT '', signals TEXT NOT NULL DEFAULT '[]', handback_check TEXT NOT NULL DEFAULT '', PRIMARY KEY (change_id, number));
CREATE TABLE delivery_evidence (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, change_id TEXT NOT NULL,
 revision INTEGER NOT NULL CHECK (revision >= 1), step TEXT NOT NULL,
 for_step TEXT NOT NULL DEFAULT '', after_merge INTEGER NOT NULL DEFAULT 0,
 result TEXT NOT NULL CHECK (result IN ('pass', 'fail', 'needs_owner', 'close')),
 commit_hash TEXT NOT NULL, fields TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(fields)),
 by_session TEXT NOT NULL, reported_by TEXT NOT NULL DEFAULT '',
 by_model TEXT NOT NULL DEFAULT '', by_model_family TEXT NOT NULL DEFAULT '',
 note TEXT NOT NULL DEFAULT '', at INTEGER NOT NULL);
CREATE INDEX delivery_evidence_change ON delivery_evidence(change_id, seq);
CREATE TRIGGER delivery_evidence_no_update BEFORE UPDATE ON delivery_evidence
BEGIN SELECT RAISE(ABORT, 'delivery evidence is append-only'); END;
CREATE TRIGGER delivery_evidence_no_delete BEFORE DELETE ON delivery_evidence
BEGIN SELECT RAISE(ABORT, 'delivery evidence is append-only'); END;
CREATE TABLE delivery_step_tasks (
 change_id TEXT NOT NULL, revision INTEGER NOT NULL, step TEXT NOT NULL,
 for_step TEXT NOT NULL DEFAULT '', after_merge INTEGER NOT NULL DEFAULT 0,
 owner_node TEXT NOT NULL, claimed_by TEXT NOT NULL DEFAULT '',
 created_at INTEGER NOT NULL, urgent INTEGER NOT NULL DEFAULT 0, last_notice_at INTEGER NOT NULL DEFAULT 0, stuck_notified INTEGER NOT NULL DEFAULT 0, waiting_reason TEXT NOT NULL DEFAULT '', waiting_at INTEGER NOT NULL DEFAULT 0, waiting_until INTEGER NOT NULL DEFAULT 0, last_notice_due_at INTEGER NOT NULL DEFAULT 0, notices TEXT NOT NULL DEFAULT '{}', delegates TEXT NOT NULL DEFAULT '[]',
 PRIMARY KEY(change_id, revision, step, for_step, after_merge));
CREATE TABLE agents (id TEXT PRIMARY KEY, display_name TEXT NOT NULL, role TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, tombstone INTEGER NOT NULL DEFAULT 0, lead_level INTEGER NOT NULL DEFAULT 0, lead_session TEXT, settings_token TEXT NOT NULL DEFAULT '', team_id TEXT NOT NULL DEFAULT '');
CREATE TABLE teams (
 id TEXT PRIMARY KEY,
 name TEXT NOT NULL,
 purpose TEXT NOT NULL DEFAULT '',
 owner_agent_id TEXT REFERENCES agents(id),
 active INTEGER NOT NULL DEFAULT 1 CHECK(active IN (0,1)),
 created_at INTEGER NOT NULL,
 updated_at INTEGER NOT NULL
, authority_mode TEXT NOT NULL DEFAULT 'charter_first', held_back TEXT NOT NULL DEFAULT '', asks_to TEXT NOT NULL DEFAULT 'owner', lead_merges TEXT NOT NULL DEFAULT 'off', settings_token TEXT NOT NULL DEFAULT '');
CREATE TRIGGER team_owner_delete BEFORE DELETE ON agents
 WHEN EXISTS(SELECT 1 FROM teams WHERE owner_agent_id=OLD.id)
 BEGIN SELECT RAISE(ABORT,'clear or transfer Team ownership first'); END;
CREATE TRIGGER team_owner_tombstone BEFORE UPDATE OF tombstone ON agents
 WHEN NEW.tombstone<>0 AND EXISTS(SELECT 1 FROM teams WHERE owner_agent_id=OLD.id)
 BEGIN SELECT RAISE(ABORT,'clear or transfer Team ownership first'); END;
CREATE TABLE standing_orders (
 id TEXT PRIMARY KEY, text TEXT NOT NULL, saved_at INTEGER NOT NULL,
 source TEXT NOT NULL DEFAULT 'owner', tags TEXT NOT NULL DEFAULT '[]', pinned INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL DEFAULT 'order', area TEXT NOT NULL DEFAULT '', ref TEXT NOT NULL DEFAULT '', action TEXT NOT NULL DEFAULT '', category TEXT NOT NULL DEFAULT '', scope TEXT NOT NULL DEFAULT 'owner', scope_ref TEXT NOT NULL DEFAULT '', name TEXT NOT NULL DEFAULT '', description TEXT NOT NULL DEFAULT '', used_at INTEGER NOT NULL DEFAULT 0, uses INTEGER NOT NULL DEFAULT 0, voided_at INTEGER NOT NULL DEFAULT 0, void_reason TEXT NOT NULL DEFAULT '');
CREATE TRIGGER bot_agent_insert AFTER INSERT ON apps WHEN NEW.kind='bot' AND NEW.revoked_at IS NULL BEGIN
 INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES(NEW.id,NEW.name,'bot',NEW.created_at,NEW.created_at,0) ON CONFLICT(id) DO NOTHING;
END;
CREATE TRIGGER bot_agent_rename AFTER UPDATE OF name ON apps WHEN NEW.kind='bot' BEGIN
 UPDATE agents SET display_name=NEW.name, updated_at=CAST(strftime('%s','now') AS INTEGER)*1000000000 WHERE id=NEW.id AND role='bot';
END;
CREATE TABLE agent_loops (
 node TEXT PRIMARY KEY,
 started_at INTEGER NOT NULL DEFAULT 0,
 last_at INTEGER NOT NULL DEFAULT 0,
 sent_at INTEGER NOT NULL DEFAULT 0,
 session_id TEXT NOT NULL DEFAULT '',
 day TEXT NOT NULL DEFAULT '',
 day_ticks INTEGER NOT NULL DEFAULT 0,
 day_progress INTEGER NOT NULL DEFAULT 0,
 streak INTEGER NOT NULL DEFAULT 0,
 last_open INTEGER NOT NULL DEFAULT 0,
 last_msgs INTEGER NOT NULL DEFAULT 0,
 announced INTEGER NOT NULL DEFAULT 0,
 awaiting INTEGER NOT NULL DEFAULT 0,
 counted INTEGER NOT NULL DEFAULT 0,
 paused INTEGER NOT NULL DEFAULT 0,
 last_result TEXT NOT NULL DEFAULT '');
CREATE INDEX agent_loops_session ON agent_loops(session_id);
CREATE TABLE quota_blocks (
 node_id TEXT NOT NULL, provider TEXT NOT NULL, window_id TEXT NOT NULL DEFAULT '',
 window_label TEXT NOT NULL DEFAULT '', resets_at INTEGER NOT NULL,
 detail TEXT NOT NULL DEFAULT '', at INTEGER NOT NULL, window_seconds INTEGER NOT NULL DEFAULT 0, budget_tokens INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY (node_id, provider, window_id));
CREATE TABLE standing_order_history(order_id TEXT NOT NULL,text TEXT NOT NULL,tags TEXT NOT NULL,changed_at INTEGER NOT NULL, kind TEXT NOT NULL DEFAULT 'order', area TEXT NOT NULL DEFAULT '', ref TEXT NOT NULL DEFAULT '');
CREATE VIRTUAL TABLE standing_orders_fts USING fts5(text,tags,content='standing_orders',content_rowid='rowid');
CREATE TRIGGER standing_orders_ai AFTER INSERT ON standing_orders BEGIN
 INSERT INTO standing_orders_fts(rowid,text,tags) VALUES(new.rowid,new.text,new.tags); END;
CREATE TABLE member_blocked_notices (
 session_id TEXT PRIMARY KEY, text_hash TEXT NOT NULL, at INTEGER NOT NULL, tick_hash TEXT NOT NULL DEFAULT '');
CREATE TRIGGER standing_orders_ad AFTER DELETE ON standing_orders BEGIN
 INSERT INTO standing_orders_fts(standing_orders_fts,rowid,text,tags) VALUES('delete',old.rowid,old.text,old.tags);
 INSERT INTO standing_order_history(order_id,text,tags,changed_at,kind,area,ref) VALUES(old.id,old.text,old.tags,unixepoch(),old.kind,old.area,old.ref); END;
CREATE TRIGGER bot_names_rename AFTER UPDATE OF name ON apps WHEN NEW.kind='bot' AND NEW.name<>OLD.name BEGIN
 UPDATE agents SET display_name=substr(display_name,1,length(display_name)-length(OLD.name)-3)||' ('||NEW.name||')',
  updated_at=CAST(strftime('%s','now') AS INTEGER)*1000000000
  WHERE role='bot' AND substr(id,1,length(NEW.id)+1)=NEW.id||'/' AND substr(display_name,-(length(OLD.name)+3))=' ('||OLD.name||')';
 UPDATE sessions SET name=substr(name,1,length(name)-length(OLD.name)-3)||' ('||NEW.name||')'
  WHERE harness='bot' AND node_id=NEW.id AND substr(native_id,1,3)='as:' AND substr(name,-(length(OLD.name)+3))=' ('||OLD.name||')';
END;
CREATE INDEX messages_waiting ON messages (recipient, state, batch_id);
CREATE TRIGGER delivery_evidence_ends_wait AFTER INSERT ON delivery_evidence
            BEGIN UPDATE delivery_step_tasks SET waiting_at=0 WHERE change_id=NEW.change_id AND waiting_at<>0; END;
CREATE TABLE nudge_pauses (
 id TEXT PRIMARY KEY,
 kind TEXT NOT NULL,
 team_id TEXT NOT NULL DEFAULT '',
 agent_id TEXT NOT NULL DEFAULT '',
 until_at INTEGER NOT NULL DEFAULT 0,
 provider_reset INTEGER NOT NULL DEFAULT 0,
 reason TEXT NOT NULL DEFAULT '',
 created_at INTEGER NOT NULL,
 created_by TEXT NOT NULL,
 ended_at INTEGER NOT NULL DEFAULT 0,
 ended_by TEXT NOT NULL DEFAULT '',
 receipt TEXT NOT NULL,
 undo_action TEXT NOT NULL,
 CHECK ((team_id='') <> (agent_id=''))
);
CREATE INDEX nudge_pauses_active ON nudge_pauses(kind,agent_id,team_id) WHERE ended_at=0;
CREATE INDEX nudge_sessions_limited ON sessions(agent_id,limited_until);
CREATE INDEX nudge_repo_sessions_limited ON sessions(repo_id,limited_until);
CREATE TABLE nudge_fires (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 kind TEXT NOT NULL,
 recipient TEXT NOT NULL,
 agent_id TEXT NOT NULL DEFAULT '',
 team_id TEXT NOT NULL DEFAULT '',
 message_id TEXT NOT NULL,
 fired_at INTEGER NOT NULL,
 followed_at INTEGER NOT NULL DEFAULT 0,
 followed_kind TEXT NOT NULL DEFAULT '',
 checked_at INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX nudge_fires_message ON nudge_fires(message_id);
CREATE INDEX nudge_fires_recent ON nudge_fires(fired_at, followed_at);
CREATE INDEX nudge_fires_recipient ON nudge_fires(recipient, followed_at, fired_at);
CREATE INDEX messages_author_time ON messages(sender, created_at);
CREATE INDEX delivery_evidence_session ON delivery_evidence(by_session, at);
CREATE INDEX messages_pair_gid ON messages
 (pair_gid, created_at, conversation_id, worker_lifecycle, worker_side, blocked, sender, owner_approved);
CREATE INDEX messages_worker_side ON messages
 (worker_side, created_at, worker_lifecycle, conversation_id, blocked);
CREATE INDEX messages_worker_conversations ON messages (conversation_id)
 WHERE worker_side <> '';
CREATE INDEX messages_normal_threads ON messages
 (pair_gid, created_at, conversation_id, worker_lifecycle, blocked, sender, owner_approved)
 WHERE worker_side = '';
CREATE INDEX messages_worker_notices ON messages (sender)
 WHERE body LIKE '[agent-net worker notice]%';
CREATE INDEX messages_worker_briefs ON messages (recipient)
 WHERE body LIKE '[agent-net worker brief]%';
CREATE TRIGGER messages_thread_ai AFTER INSERT ON messages BEGIN
 UPDATE messages SET pair_gid = CASE
 WHEN sender = 'agent-net' OR recipient = 'agent-net' THEN conversation_id
 WHEN sender < recipient THEN 'pair:' || sender || char(0) || recipient
 ELSE 'pair:' || recipient || char(0) || sender END, worker_lifecycle = CASE WHEN body LIKE '[agent-net worker notice]%' AND (
 instr(body, char(10)||'status: started'||char(10)) > 0 OR
 instr(body, char(10)||'status: difficulty'||char(10)) > 0 OR
 instr(body, char(10)||'status: queued'||char(10)) > 0 OR
 instr(body, char(10)||'status: not started'||char(10)) > 0) THEN 1 ELSE 0 END, blocked = CASE WHEN body LIKE '%blocked on%' OR body LIKE '%blocked by%'
 OR body LIKE '%blocked:%' OR body LIKE '%is blocked%' OR body LIKE '%I am blocked%'
 THEN 1 ELSE 0 END, worker_side = CASE WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender AND s.worker <> '')
			OR (NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.sender
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.sender
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.sender
		WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient AND s.worker <> '')
			OR (NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.recipient
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.recipient
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.recipient ELSE '' END WHERE rowid = new.rowid;
END;
CREATE TRIGGER messages_thread_au AFTER UPDATE OF body ON messages BEGIN
 UPDATE messages SET pair_gid = CASE
 WHEN sender = 'agent-net' OR recipient = 'agent-net' THEN conversation_id
 WHEN sender < recipient THEN 'pair:' || sender || char(0) || recipient
 ELSE 'pair:' || recipient || char(0) || sender END, worker_lifecycle = CASE WHEN body LIKE '[agent-net worker notice]%' AND (
 instr(body, char(10)||'status: started'||char(10)) > 0 OR
 instr(body, char(10)||'status: difficulty'||char(10)) > 0 OR
 instr(body, char(10)||'status: queued'||char(10)) > 0 OR
 instr(body, char(10)||'status: not started'||char(10)) > 0) THEN 1 ELSE 0 END, blocked = CASE WHEN body LIKE '%blocked on%' OR body LIKE '%blocked by%'
 OR body LIKE '%blocked:%' OR body LIKE '%is blocked%' OR body LIKE '%I am blocked%'
 THEN 1 ELSE 0 END, worker_side = CASE WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender AND s.worker <> '')
			OR (NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.sender
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.sender
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.sender
		WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient AND s.worker <> '')
			OR (NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.recipient
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.recipient
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.recipient ELSE '' END WHERE rowid = new.rowid;
END;
CREATE TRIGGER sessions_worker_ai AFTER INSERT ON sessions WHEN new.worker <> '' BEGIN
 UPDATE messages SET worker_side = CASE WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender AND s.worker <> '')
			OR (NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.sender
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.sender
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.sender
		WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient AND s.worker <> '')
			OR (NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.recipient
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.recipient
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.recipient ELSE '' END WHERE sender = new.id OR recipient = new.id;
END;
CREATE TRIGGER sessions_worker_au AFTER UPDATE OF worker ON sessions WHEN old.worker <> new.worker BEGIN
 UPDATE messages SET worker_side = CASE WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender AND s.worker <> '')
			OR (NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.sender
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.sender
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.sender
		WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient AND s.worker <> '')
			OR (NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.recipient
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.recipient
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.recipient ELSE '' END WHERE sender = new.id OR recipient = new.id;
END;
CREATE TRIGGER sessions_worker_ad AFTER DELETE ON sessions WHEN old.worker <> '' BEGIN
 UPDATE messages SET worker_side = CASE WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender AND s.worker <> '')
			OR (NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.sender) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.sender
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.sender
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.sender
		WHEN (EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient AND s.worker <> '')
			OR (NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = messages.recipient) AND (
				EXISTS (SELECT 1 FROM messages x WHERE x.sender = messages.recipient
					AND x.body LIKE '[agent-net worker notice]%'
					AND instr(x.body, char(10)||'status: not started'||char(10)) = 0)
				OR EXISTS (SELECT 1 FROM messages x WHERE x.recipient = messages.recipient
					AND x.body LIKE '[agent-net worker brief]%')))) THEN messages.recipient ELSE '' END WHERE sender = old.id OR recipient = old.id;
END;
CREATE INDEX messages_cto_rate_hold ON messages(hold_kind, hold_until) WHERE hold_kind<>'';
CREATE TABLE project_bar_rules (
  project TEXT NOT NULL, n INTEGER NOT NULL, text TEXT NOT NULL,
  source TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL,
  PRIMARY KEY(project,n));
CREATE INDEX worker_runs_session ON worker_runs (session_id, id);
CREATE UNIQUE INDEX standing_orders_note_name ON standing_orders(scope, scope_ref, name) WHERE name<>'';
CREATE TRIGGER standing_orders_au AFTER UPDATE ON standing_orders
 WHEN old.text IS NOT new.text OR old.tags IS NOT new.tags OR old.kind IS NOT new.kind OR old.area IS NOT new.area OR old.ref IS NOT new.ref OR old.description IS NOT new.description BEGIN
 INSERT INTO standing_orders_fts(standing_orders_fts,rowid,text,tags) VALUES('delete',old.rowid,old.text,old.tags);
 INSERT INTO standing_orders_fts(rowid,text,tags) VALUES(new.rowid,new.text,new.tags);
 INSERT INTO standing_order_history(order_id,text,tags,changed_at,kind,area,ref) VALUES(old.id,old.text,old.tags,unixepoch(),old.kind,old.area,old.ref); END;
CREATE TRIGGER edge_kinds_insert AFTER INSERT ON graph_edges BEGIN
 UPDATE graph_edges SET
 source_kind=CASE WHEN NEW.kind='depends' THEN 'repo' WHEN NEW.kind IN ('governs','reports_to') THEN 'agent' WHEN NEW.source LIKE '/delivery/%' THEN 'special' ELSE 'agent' END,
 target_kind=CASE WHEN NEW.kind='governs' THEN 'agent' WHEN NEW.kind='reports_to' AND NEW.target='owner' THEN 'special' WHEN NEW.kind='reports_to' THEN 'agent' ELSE 'repo' END
 WHERE source=NEW.source AND target=NEW.target AND kind=NEW.kind;
END;
CREATE TRIGGER edge_history_kinds_insert AFTER INSERT ON graph_history WHEN NEW.type='edge' BEGIN
 UPDATE graph_history SET
 source_kind=CASE WHEN NEW.attr='depends' THEN 'repo' WHEN NEW.attr IN ('governs','reports_to') THEN 'agent' WHEN NEW.node LIKE '/delivery/%' THEN 'special' ELSE 'agent' END,
 target_kind=CASE WHEN NEW.attr='governs' THEN 'agent'
  WHEN NEW.attr='reports_to' AND json_extract(CASE WHEN json_valid(NEW.new_value) THEN NEW.new_value ELSE NEW.old_value END,'$.to')='owner' THEN 'special'
  WHEN NEW.attr='reports_to' THEN 'agent' ELSE 'repo' END WHERE id=NEW.id;
END;
CREATE TABLE node_scopes (
 node TEXT NOT NULL REFERENCES agents(id), kind TEXT NOT NULL, over_ref TEXT NOT NULL,
 note TEXT NOT NULL DEFAULT '', set_by TEXT NOT NULL, set_at INTEGER NOT NULL,
 PRIMARY KEY(node, kind, over_ref));
CREATE TABLE model_prices (
  id TEXT PRIMARY KEY, prompt REAL NOT NULL, completion REAL NOT NULL,
  cache_read REAL NOT NULL DEFAULT 0, cache_write REAL NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL);
CREATE TABLE skill_archive (
 name TEXT NOT NULL,
 version INTEGER NOT NULL,
 hash TEXT NOT NULL,
 content BLOB NOT NULL,
 description TEXT NOT NULL DEFAULT '',
 tokens INTEGER NOT NULL DEFAULT 0,
 source_kind TEXT NOT NULL DEFAULT 'machine',
 source_node TEXT NOT NULL DEFAULT '',
 source_path TEXT NOT NULL DEFAULT '',
 source_url TEXT NOT NULL DEFAULT '',
 source_commit TEXT NOT NULL DEFAULT '',
 source_session TEXT NOT NULL DEFAULT '',
 added_by TEXT NOT NULL DEFAULT '',
 added_at INTEGER NOT NULL,
 removed_at INTEGER NOT NULL DEFAULT 0, source_project TEXT NOT NULL DEFAULT '', context_tokens INTEGER NOT NULL DEFAULT 0, in_use INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(name, version));
CREATE UNIQUE INDEX skill_archive_content ON skill_archive(name, hash);
CREATE INDEX skill_archive_live ON skill_archive(name, removed_at);
CREATE TABLE skill_node_lists (
 level TEXT NOT NULL,
 scope TEXT NOT NULL DEFAULT '',
 name TEXT NOT NULL,
 action TEXT NOT NULL,
 pin INTEGER NOT NULL DEFAULT 0,
 added_by TEXT NOT NULL DEFAULT '',
 added_at INTEGER NOT NULL,
 PRIMARY KEY(level, scope, name));
CREATE INDEX skill_node_lists_node ON skill_node_lists(level, scope);
CREATE TABLE friction (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 project TEXT NOT NULL DEFAULT '',
 session TEXT NOT NULL DEFAULT '',
 change_id TEXT NOT NULL DEFAULT '',
 harness TEXT NOT NULL DEFAULT '',
 model TEXT NOT NULL DEFAULT '',
 area TEXT NOT NULL,
 text TEXT NOT NULL,
 created_at INTEGER NOT NULL,
 digest_id TEXT NOT NULL DEFAULT ''
, status TEXT NOT NULL DEFAULT 'new', status_by TEXT NOT NULL DEFAULT '', status_at INTEGER NOT NULL DEFAULT 0, status_link TEXT NOT NULL DEFAULT '', status_note TEXT NOT NULL DEFAULT '');
CREATE INDEX friction_recent ON friction(created_at DESC, id DESC);
CREATE INDEX friction_project ON friction(project, created_at DESC);
CREATE INDEX friction_area ON friction(area, created_at DESC);
CREATE TABLE skill_archive_blocks (
 name TEXT NOT NULL,
 hash TEXT NOT NULL DEFAULT '',
 actor TEXT NOT NULL DEFAULT '',
 at INTEGER NOT NULL,
 PRIMARY KEY(name, hash));
CREATE TABLE pick_candidates (
 run_id TEXT NOT NULL,
 pos INTEGER NOT NULL,
 name TEXT NOT NULL DEFAULT '',
 harness TEXT NOT NULL DEFAULT '',
 provider TEXT NOT NULL DEFAULT '',
 model TEXT NOT NULL DEFAULT '',
 effort TEXT NOT NULL DEFAULT '',
 rule TEXT NOT NULL,
 bucket_lo REAL NOT NULL,
 bucket_hi REAL NOT NULL,
 fallback TEXT NOT NULL DEFAULT '',
 cell_score REAL,
 cell_low REAL,
 cell_high REAL,
 cell_n INTEGER,
 is_allowed INTEGER NOT NULL,
 is_qualified INTEGER NOT NULL,
 is_prior INTEGER NOT NULL,
 is_best INTEGER NOT NULL,
 is_chosen INTEGER NOT NULL,
 is_winner INTEGER NOT NULL,
 left_out_reason TEXT NOT NULL DEFAULT '',
 cost_known INTEGER,
 cost_recorded INTEGER,
 price_unknown INTEGER,
 cost_per_run REAL,
 p_clean REAL,
 rescue_cost REAL,
 expected_cost REAL,
 pace_room REAL,
 pace_factor REAL NOT NULL,
 adjusted_cost REAL,
 weight REAL NOT NULL DEFAULT 0,
 probability REAL NOT NULL DEFAULT 0,
 skipped_reason TEXT NOT NULL DEFAULT '',
 explore INTEGER NOT NULL DEFAULT 0,
 explore_credit_before REAL,
 explore_credit_after REAL,
 margin REAL,
 PRIMARY KEY(run_id, pos));
CREATE TABLE "charter_values" (
 level TEXT NOT NULL CHECK(level IN ('global','team','repo','agent')),
 scope TEXT NOT NULL, attr TEXT NOT NULL, value TEXT NOT NULL,
 updated_at INTEGER NOT NULL, updated_by TEXT NOT NULL,
 PRIMARY KEY(level,scope,attr), CHECK(level<>'global' OR scope=''));
CREATE UNIQUE INDEX worker_defects_auto_key ON worker_defects(auto_change_id, auto_kind, auto_revision);
CREATE TABLE oauth_attempts (
 kind TEXT NOT NULL CHECK (kind IN ('code_miss', 'registration')),
 source TEXT NOT NULL,
 at INTEGER NOT NULL);
CREATE INDEX oauth_attempts_source ON oauth_attempts (kind, source, at);
CREATE TABLE gateway_state (key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at INTEGER NOT NULL DEFAULT 0);
CREATE INDEX messages_owner_prompt ON messages (created_at) WHERE owner_prompt <> '';
CREATE INDEX friction_read ON friction(id DESC, project, area, created_at, session, change_id, harness, model, text, status, status_by, status_at, status_link, status_note);
CREATE INDEX friction_project_id ON friction(project, id DESC, area, created_at, session, change_id, harness, model, text, status, status_by, status_at, status_link, status_note);
CREATE INDEX friction_area_id ON friction(area, id DESC, project, created_at, session, change_id, harness, model, text, status, status_by, status_at, status_link, status_note);
CREATE TRIGGER settings_token_agent_tombstone AFTER UPDATE OF tombstone ON agents WHEN NEW.tombstone<>0 BEGIN
 UPDATE agents SET settings_token='' WHERE id=NEW.id;
END;
CREATE TABLE "worker_starts" (
 ref TEXT PRIMARY KEY, node_id TEXT NOT NULL, owner TEXT NOT NULL,
 project TEXT NOT NULL DEFAULT '', harness TEXT NOT NULL DEFAULT '',
 permissions TEXT NOT NULL DEFAULT '', session_id TEXT NOT NULL DEFAULT '',
 state TEXT NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'starting', 'closed', 'not_started', 'refused')),
 created_at INTEGER NOT NULL, closed_at INTEGER NOT NULL DEFAULT 0,
 legacy_ref TEXT NOT NULL DEFAULT '', launch_state TEXT NOT NULL DEFAULT '',
 caller_agent_id TEXT REFERENCES agents(id), done TEXT NOT NULL DEFAULT '[]',
 brief_hash TEXT NOT NULL DEFAULT '', not_attempted_at INTEGER NOT NULL DEFAULT 0,
 task_key TEXT NOT NULL DEFAULT '', failures TEXT NOT NULL DEFAULT '', owner_choice TEXT NOT NULL DEFAULT '');
CREATE INDEX worker_starts_legacy_ref ON worker_starts(legacy_ref) WHERE legacy_ref <> '';
CREATE TRIGGER worker_runs_version_insert AFTER INSERT ON worker_runs
 BEGIN UPDATE gateway_state SET value = CAST(value AS INTEGER) + 1 WHERE key = 'worker_runs_version'; END;
CREATE TRIGGER worker_runs_version_update AFTER UPDATE ON worker_runs
 BEGIN UPDATE gateway_state SET value = CAST(value AS INTEGER) + 1 WHERE key = 'worker_runs_version'; END;
CREATE TRIGGER worker_runs_version_delete AFTER DELETE ON worker_runs
 BEGIN UPDATE gateway_state SET value = CAST(value AS INTEGER) + 1 WHERE key = 'worker_runs_version'; END;
CREATE INDEX nodes_code_hash ON nodes (code_hash) WHERE code_hash <> '';
CREATE TABLE "repos" (
 id TEXT PRIMARY KEY,
 display_name TEXT NOT NULL,
 created_at INTEGER NOT NULL,
 updated_at INTEGER NOT NULL,
 archived INTEGER NOT NULL DEFAULT 0,
 held_back TEXT NOT NULL DEFAULT '',
 lead_agent_id TEXT,
 team_id TEXT NOT NULL DEFAULT '', settings_token TEXT NOT NULL DEFAULT '', bar_next INTEGER NOT NULL DEFAULT 0, train_fails INTEGER NOT NULL DEFAULT 0, train_last_run TEXT NOT NULL DEFAULT '', merger_node TEXT NOT NULL DEFAULT '', merger_session TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX repos_merger_session ON repos(merger_session) WHERE merger_session<>'';
CREATE TRIGGER remove_project_merger AFTER DELETE ON sessions BEGIN
 UPDATE repos SET merger_session='',merger_node='' WHERE merger_session=OLD.id;
END;
CREATE TRIGGER merger_removed AFTER UPDATE OF merger_session ON repos
WHEN OLD.merger_session<>'' AND NEW.merger_session='' BEGIN
UPDATE messages SET state='expired' WHERE state IN ('stored','dispatched','failed') AND id IN (
SELECT d.value FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id JOIN json_each(t.notices) d
WHERE t.owner_node='/merger' AND c.project=OLD.id);
UPDATE delivery_step_tasks SET notices='{}',owner_node='/caller',claimed_by='',urgent=1
WHERE owner_node='/merger' AND change_id IN (SELECT c.id FROM delivery_changes c WHERE c.project=OLD.id);
INSERT OR IGNORE INTO graph_edges(source,target,kind,mode,rule,source_kind,target_kind)
SELECT '/delivery/caller',target,kind,mode,rule,'special','repo' FROM graph_edges
WHERE source='/delivery/merger' AND target=OLD.id AND kind<>'accepts';
DELETE FROM graph_edges WHERE source='/delivery/merger' AND target=OLD.id AND kind<>'accepts';
INSERT INTO setting_history(revision,seq,key,level,scope,item,old_value,new_value,actor,reason,cause,at)
 SELECT COALESCE(MAX(revision),0)+1,0,'revision','network','network','',NULL,'"bump"','agent-net','settings revision','cutover',0 FROM setting_history;
END;
CREATE INDEX repos_team ON repos(team_id);
CREATE TRIGGER session_identity_repo_update AFTER UPDATE OF repo_project ON sessions BEGIN
 UPDATE sessions SET repo_id=(SELECT id FROM repos WHERE id=NEW.repo_project) WHERE id=NEW.id AND NEW.harness NOT IN ('cto','owner');
END;
CREATE TRIGGER repo_agent_project_insert AFTER INSERT ON projects WHEN NEW.name<>'' AND NOT EXISTS (SELECT 1 FROM agents WHERE id=NEW.name AND role='architect' AND tombstone=0) BEGIN
 INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES(NEW.name,NEW.name,'',NEW.added_at,NEW.added_at,0) ON CONFLICT(id) DO NOTHING;
 INSERT INTO repos(id,display_name,created_at,updated_at,lead_agent_id) VALUES(NEW.name,NEW.name,NEW.added_at,NEW.added_at,CASE WHEN EXISTS (SELECT 1 FROM agents WHERE id=NEW.name AND tombstone=0) THEN NEW.name ELSE NULL END) ON CONFLICT(id) DO NOTHING;
END;
CREATE TRIGGER repo_agent_project_update AFTER UPDATE OF name ON projects WHEN NEW.name<>'' AND NOT EXISTS (SELECT 1 FROM agents WHERE id=NEW.name AND role='architect' AND tombstone=0) BEGIN
 INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES(NEW.name,NEW.name,'',NEW.checked_at,NEW.checked_at,0) ON CONFLICT(id) DO NOTHING;
 INSERT INTO repos(id,display_name,created_at,updated_at,lead_agent_id) VALUES(NEW.name,NEW.name,NEW.checked_at,NEW.checked_at,CASE WHEN EXISTS (SELECT 1 FROM agents WHERE id=NEW.name AND tombstone=0) THEN NEW.name ELSE NULL END) ON CONFLICT(id) DO NOTHING;
END;
CREATE TRIGGER repo_agent_session_insert AFTER INSERT ON sessions WHEN NEW.repo_project<>'' AND NOT EXISTS (SELECT 1 FROM agents WHERE id=NEW.repo_project AND role='architect' AND tombstone=0) BEGIN
 INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES(NEW.repo_project,NEW.repo_project,'',NEW.created_at,NEW.created_at,0) ON CONFLICT(id) DO NOTHING;
 INSERT INTO repos(id,display_name,created_at,updated_at,lead_agent_id) VALUES(NEW.repo_project,NEW.repo_project,NEW.created_at,NEW.created_at,CASE WHEN EXISTS (SELECT 1 FROM agents WHERE id=NEW.repo_project AND tombstone=0) THEN NEW.repo_project ELSE NULL END) ON CONFLICT(id) DO NOTHING;
END;
CREATE TRIGGER repo_agent_session_update AFTER UPDATE OF repo_project ON sessions WHEN NEW.repo_project<>'' AND NOT EXISTS (SELECT 1 FROM agents WHERE id=NEW.repo_project AND role='architect' AND tombstone=0) BEGIN
 INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES(NEW.repo_project,NEW.repo_project,'',NEW.last_seen,NEW.last_seen,0) ON CONFLICT(id) DO NOTHING;
 INSERT INTO repos(id,display_name,created_at,updated_at,lead_agent_id) VALUES(NEW.repo_project,NEW.repo_project,NEW.last_seen,NEW.last_seen,CASE WHEN EXISTS (SELECT 1 FROM agents WHERE id=NEW.repo_project AND tombstone=0) THEN NEW.repo_project ELSE NULL END) ON CONFLICT(id) DO NOTHING;
END;
CREATE TRIGGER repo_live_lead_insert BEFORE INSERT ON repos
 WHEN NEW.lead_agent_id IS NOT NULL AND NEW.lead_agent_id<>'' AND EXISTS (SELECT 1 FROM agents WHERE id=NEW.lead_agent_id AND tombstone<>0)
 BEGIN SELECT RAISE(ABORT,'tombstoned agent cannot lead a repo'); END;
CREATE TRIGGER repo_live_lead_update BEFORE UPDATE OF lead_agent_id ON repos
 WHEN NEW.lead_agent_id IS NOT NULL AND NEW.lead_agent_id<>'' AND EXISTS (SELECT 1 FROM agents WHERE id=NEW.lead_agent_id AND tombstone<>0)
 BEGIN SELECT RAISE(ABORT,'tombstoned agent cannot lead a repo'); END;
CREATE TRIGGER repo_lead_delete BEFORE DELETE ON agents
 WHEN EXISTS(SELECT 1 FROM repos WHERE lead_agent_id=OLD.id)
 BEGIN SELECT RAISE(ABORT,'clear or transfer Repo lead first'); END;
CREATE TRIGGER repo_lead_tombstone BEFORE UPDATE OF tombstone ON agents
 WHEN NEW.tombstone<>0 AND EXISTS(SELECT 1 FROM repos WHERE lead_agent_id=OLD.id)
 BEGIN SELECT RAISE(ABORT,'clear or transfer Repo lead first'); END;
CREATE INDEX agents_team ON agents(team_id);
CREATE TRIGGER bot_agent_revoke AFTER UPDATE OF revoked_at ON apps WHEN NEW.kind='bot' AND OLD.revoked_at IS NULL AND NEW.revoked_at IS NOT NULL BEGIN
 INSERT INTO graph_history(type,node,attr,old_value,new_value,at,actor,target_kind)
  SELECT 'team',team_id,'membership:agent:'||NEW.id,team_id,'',NEW.revoked_at,'apps','' FROM agents WHERE id=NEW.id AND team_id<>'';
 UPDATE agents SET team_id='', tombstone=CASE WHEN role='bot' THEN 1 ELSE tombstone END, updated_at=CASE WHEN role='bot' THEN NEW.revoked_at ELSE updated_at END WHERE id=NEW.id;
END;
CREATE TRIGGER bot_names_revoke AFTER UPDATE OF revoked_at ON apps WHEN NEW.kind='bot' AND OLD.revoked_at IS NULL AND NEW.revoked_at IS NOT NULL BEGIN
 INSERT INTO graph_history(type,node,attr,old_value,new_value,at,actor,target_kind)
  SELECT 'team',team_id,'membership:agent:'||id,team_id,'',NEW.revoked_at,'apps','' FROM agents WHERE team_id<>'' AND substr(id,1,length(NEW.id)+1)=NEW.id||'/';
 UPDATE agents SET team_id='', tombstone=1, updated_at=NEW.revoked_at WHERE role='bot' AND substr(id,1,length(NEW.id)+1)=NEW.id||'/';
END;
CREATE INDEX graph_outcomes_overrule_msg ON graph_outcomes(overrule_message_id) WHERE overrule_message_id<>'';
CREATE TABLE "charter_drafts" (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 level TEXT NOT NULL CHECK(level IN ('repo','agent','team','bar')),
 scope TEXT NOT NULL, attr TEXT NOT NULL, value TEXT NOT NULL,
 source TEXT NOT NULL, source_hash TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('asked','pending','accepted','rejected','superseded')),
 drafted_by TEXT NOT NULL DEFAULT '',
 created_at INTEGER NOT NULL,
 decided_at INTEGER NOT NULL DEFAULT 0, decided_by TEXT NOT NULL DEFAULT '',
 asked_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX charter_drafts_key ON charter_drafts(level,scope,attr,status);
CREATE UNIQUE INDEX skill_archive_in_use ON skill_archive(name) WHERE in_use=1;
CREATE TABLE skill_changes (
 id TEXT PRIMARY KEY,
 kind TEXT NOT NULL CHECK (kind IN ('archive', 'list')),
 action TEXT NOT NULL DEFAULT '',
 name TEXT NOT NULL DEFAULT '',
 version INTEGER NOT NULL DEFAULT 0,
 versions TEXT NOT NULL DEFAULT '[]',
 restored INTEGER NOT NULL DEFAULT 0,
 previous INTEGER NOT NULL DEFAULT 0,
 level TEXT NOT NULL DEFAULT '',
 scope TEXT NOT NULL DEFAULT '',
 before TEXT NOT NULL DEFAULT '',
 after TEXT NOT NULL DEFAULT '',
 actor TEXT NOT NULL DEFAULT '',
 at INTEGER NOT NULL,
 undone_at INTEGER NOT NULL DEFAULT 0);
CREATE UNIQUE INDEX apps_active_name ON apps (name) WHERE revoked_at IS NULL AND state = 'approved';
CREATE INDEX apps_client ON apps (client_id);
CREATE TABLE pick_quota (
 run_id TEXT PRIMARY KEY,
 read TEXT NOT NULL,
 run_end TEXT NOT NULL DEFAULT '');
CREATE TRIGGER merger_replaced AFTER UPDATE OF merger_session ON repos
WHEN OLD.merger_session<>'' AND NEW.merger_session<>'' AND OLD.merger_session<>NEW.merger_session BEGIN
UPDATE messages SET state='expired' WHERE state IN ('stored','dispatched','failed') AND id IN (
SELECT d.value FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id JOIN json_each(t.notices) d
WHERE t.owner_node='/merger' AND c.project=OLD.id);
UPDATE delivery_step_tasks SET notices='{}',owner_node='/merger',claimed_by='',urgent=1
WHERE owner_node='/merger' AND change_id IN (SELECT c.id FROM delivery_changes c WHERE c.project=OLD.id);
END;

-- The rows the migrations seeded: the CTO agent with its default charter and
-- scopes, and the gateway_state markers. One time stamp serves every row.
CREATE TEMP TABLE baseline_now AS SELECT CAST(unixepoch('subsec') * 1000 AS INTEGER) * 1000000 AS at;
INSERT INTO graph_history (id, type, node, attr, old_value, new_value, at, actor, source_kind, target_kind) VALUES (1, 'agent_charter', 'cto', 'accepts', '', 'CTO tools for lead-level agents; quota and capacity checks; graph, charter and edge changes; second opinions on design', (SELECT at FROM temp.baseline_now), 'agent-net default', '', 'agent');
INSERT INTO graph_history (id, type, node, attr, old_value, new_value, at, actor, source_kind, target_kind) VALUES (2, 'agent_charter', 'cto', 'refuses', '', 'Peer-relayed owner approvals (he confirms himself); product code (workers write it); work inside a repo (ask its lead); destructive ops without the owner', (SELECT at FROM temp.baseline_now), 'agent-net default', '', 'agent');
INSERT INTO graph_history (id, type, node, attr, old_value, new_value, at, actor, source_kind, target_kind) VALUES (3, 'agent_charter', 'cto', 'escalate', '', 'Money, secrets, security or permission changes, destructive or irreversible acts: one-line question plus a recommendation to the owner.', (SELECT at FROM temp.baseline_now), 'agent-net default', '', 'agent');
INSERT INTO graph_history (id, type, node, attr, old_value, new_value, at, actor, source_kind, target_kind) VALUES (4, 'agent_charter', 'cto', 'rules', '', 'Act only on the owner''s direct asks; a remark is not an order. One complete brief per decision, facts checked first. Report outcomes, not traffic. Short, plain replies, basics first.', (SELECT at FROM temp.baseline_now), 'agent-net default', '', 'agent');
INSERT INTO graph_history (id, type, node, attr, old_value, new_value, at, actor, source_kind, target_kind) VALUES (5, 'scope', 'cto', 'admin all', '', '{"node":"cto","kind":"admin","over":"all"}', (SELECT at FROM temp.baseline_now), 'migration', '', '');
INSERT INTO graph_history (id, type, node, attr, old_value, new_value, at, actor, source_kind, target_kind) VALUES (6, 'scope', 'cto', 'permissions all', '', '{"node":"cto","kind":"permissions","over":"all","note":"on owner words"}', (SELECT at FROM temp.baseline_now), 'migration', '', '');
INSERT INTO agents (id, display_name, role, created_at, updated_at, tombstone, lead_level, lead_session, settings_token, team_id) VALUES ('cto', 'CTO', 'cto', 0, 0, 0, 0, NULL, lower(hex(randomblob(16))), '');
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
INSERT INTO gateway_state (key, value, updated_at) VALUES ('settings_network_token', lower(hex(randomblob(16))), 0);
INSERT INTO gateway_state (key, value, updated_at) VALUES ('worker_runs_version', '0', 0);
DROP TABLE temp.baseline_now;
