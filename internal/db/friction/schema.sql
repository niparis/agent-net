-- The friction table as the migrations leave it at version 281: the baseline
-- table, then migration 281, which drops digest_id and the three wide indexes
-- and adds the slim ones. sqlc reads this file to type the queries in
-- queries.sql. It is a copy, so it must change with every migration that
-- changes friction. TestFrictionSQLCSchemaMatchesMigratedStore runs this file
-- and compares it with the table a migrated store has.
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
 status TEXT NOT NULL DEFAULT 'new', status_by TEXT NOT NULL DEFAULT '', status_at INTEGER NOT NULL DEFAULT 0, status_link TEXT NOT NULL DEFAULT '', status_note TEXT NOT NULL DEFAULT ''
);
CREATE INDEX friction_recent ON friction(created_at DESC, id DESC);
CREATE INDEX friction_project ON friction(project, created_at DESC);
CREATE INDEX friction_area ON friction(area, created_at DESC);
CREATE INDEX friction_project_id ON friction(project, id DESC);
CREATE INDEX friction_area_id ON friction(area, id DESC);
CREATE INDEX friction_status_id ON friction(status, id DESC);
