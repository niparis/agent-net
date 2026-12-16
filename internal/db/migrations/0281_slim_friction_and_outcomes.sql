DROP INDEX friction_read;
DROP INDEX friction_project_id;
DROP INDEX friction_area_id;
ALTER TABLE friction DROP COLUMN digest_id;
CREATE INDEX friction_project_id ON friction(project, id DESC);
CREATE INDEX friction_area_id ON friction(area, id DESC);
CREATE INDEX friction_status_id ON friction(status, id DESC);
CREATE TABLE graph_outcomes_new (overrule_message_id TEXT NOT NULL PRIMARY KEY);
INSERT OR IGNORE INTO graph_outcomes_new(overrule_message_id)
 SELECT overrule_message_id FROM graph_outcomes WHERE overrule_message_id<>'';
DROP TABLE graph_outcomes;
ALTER TABLE graph_outcomes_new RENAME TO graph_outcomes;
