package gateway

import (
	"path/filepath"
	"testing"
)

// A gateway.db with Team rows loses the Teams and everything scoped to one,
// and keeps the rest. The file is made from the baseline schema, as every
// shipped gateway left it.
func TestMigrationRemovesTeams(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "gateway.db")
	s, err := openStoreWith(path, storeOpen{migrations: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO agents(id,display_name,created_at,updated_at,team_id) VALUES('dev','dev',1,1,'crew')`,
		`INSERT INTO repos(id,display_name,created_at,updated_at,team_id,held_back) VALUES('app','app',1,1,'crew','deploys')`,
		`INSERT INTO teams(id,name,owner_agent_id,created_at,updated_at) VALUES('crew','Crew','dev',1,1)`,
		`INSERT INTO charter_values(level,scope,attr,value,updated_at,updated_by) VALUES('team','crew','rules','x',1,'owner'),('repo','app','rules','y',1,'owner')`,
		`INSERT INTO setting_values(key,level,scope,value,revision) VALUES('k','team','crew','1',1),('k','repo','app','1',1)`,
		`INSERT INTO skill_node_lists(level,scope,name,action,added_at,added_by) VALUES('team','crew','s','add',1,'owner'),('repo','app','s','add',1,'owner')`,
		`INSERT INTO node_scopes(node,kind,over_ref,set_by,set_at) VALUES('dev','admin','team:crew','owner',1),('dev','admin','repo:app','owner',1)`,
		`INSERT INTO nudge_pauses(id,kind,team_id,created_at,created_by,receipt,undo_action) VALUES('np_team','idle_check','crew',1,'chief','r','pause')`,
		`INSERT INTO apps(id,name,kind,client_id,client_name,created_at) VALUES('bot1','helper','bot','c','c',1)`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenStore(path)
	if err != nil {
		t.Fatalf("upgrade from the baseline: %v", err)
	}
	defer s.Close()
	count := func(query string) int {
		t.Helper()
		var n int
		if err := s.db.QueryRow(query).Scan(&n); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return n
	}
	for query, want := range map[string]int{
		`SELECT COUNT(*) FROM sqlite_master WHERE name='teams' OR name LIKE 'team_owner%' OR name IN ('agents_team','repos_team')`: 0,
		`SELECT COUNT(*) FROM pragma_table_info('agents') WHERE name='team_id'`:                                                    0,
		`SELECT COUNT(*) FROM pragma_table_info('repos') WHERE name IN ('team_id','held_back')`:                                    0,
		`SELECT COUNT(*) FROM charter_values WHERE level='team'`:                                                                   0,
		`SELECT COUNT(*) FROM charter_values WHERE level='repo' AND scope='app'`:                                                   1,
		`SELECT COUNT(*) FROM setting_values WHERE level='team'`:                                                                   0,
		`SELECT COUNT(*) FROM setting_values WHERE level='repo' AND scope='app'`:                                                   1,
		`SELECT COUNT(*) FROM skill_node_lists`:                                                                                    1,
		`SELECT COUNT(*) FROM node_scopes WHERE node='dev'`:                                                                        1,
		`SELECT COUNT(*) FROM nudge_pauses WHERE ended_at=0`:                                                                       0,
	} {
		if got := count(query); got != want {
			t.Errorf("%s = %d, want %d", query, got, want)
		}
	}
	// The bot triggers named team_id; a revoke must still retire the bot.
	if _, err := s.db.Exec(`UPDATE apps SET revoked_at=2 WHERE id='bot1'`); err != nil {
		t.Fatalf("revoke a bot after the upgrade: %v", err)
	}
	if count(`SELECT tombstone FROM agents WHERE id='bot1'`) != 1 {
		t.Error("revoked bot was not retired")
	}
}
