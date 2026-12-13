package gateway

import (
	"path/filepath"
	"testing"
)

// A gateway.db with Team rows loses the Teams and keeps what they gave: the
// team's charter, settings, skill lists and scopes go down to each repo of an
// active team, and a repo's own value still wins. A team Agent with no repo
// takes the team's rows at the agent level. A team rule keeps its force: it
// becomes one repo rule per repo, and a team name that is a repo becomes that
// repo. The file is made from the baseline schema, as every shipped gateway
// left it.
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
		`INSERT INTO repos(id,display_name,created_at,updated_at,team_id) VALUES('lib','lib',1,1,'crew')`,
		`INSERT INTO repos(id,display_name,created_at,updated_at,lead_agent_id) VALUES('ops','ops',1,1,'dev')`,
		`INSERT INTO repos(id,display_name,created_at,updated_at,team_id) VALUES('arch','arch',1,1,'old')`,
		`INSERT INTO repos(id,display_name,created_at,updated_at) VALUES('gone','gone',1,1)`,
		`INSERT INTO teams(id,name,purpose,owner_agent_id,created_at,updated_at) VALUES('crew','Crew','Build the crew','dev',1,1)`,
		`INSERT INTO teams(id,name,owner_agent_id,created_at,updated_at,active) VALUES('old','Old','dev',1,1,0)`,
		`INSERT INTO charter_values(level,scope,attr,value,updated_at,updated_by) VALUES('team','crew','rules','x',1,'owner'),('team','crew','work_mode','w',1,'owner'),('repo','app','rules','y',1,'owner'),('repo','app','work_mode','own',1,'owner'),('team','old','rules','z',1,'owner')`,
		`INSERT INTO setting_values(key,level,scope,value,revision) VALUES('k','team','crew','1',1),('m','team','crew','2',1),('k','repo','app','2',1)`,
		`INSERT INTO skill_node_lists(level,scope,name,action,added_at,added_by) VALUES('team','crew','s','add',1,'owner'),('team','crew','t','add',1,'owner'),('repo','app','s','remove',1,'owner')`,
		`INSERT INTO node_scopes(node,kind,over_ref,note,set_by,set_at) VALUES('dev','merge','team:crew','for the crew','owner',7),('dev','merge','repo:app','own note','owner',1),('dev','admin','repo:app','','owner',1)`,
		// One live team rule over a team with two repos, one over a team that
		// matches a repo name, and one over a name that matches nothing.
		`INSERT INTO standing_orders(id,text,saved_at,source,tags,pinned,updated_at,kind,area,ref,action,category) VALUES('so_team','Clear the build cache',7,'owner','["ops"]',1,7,'rule','team:crew','','merge','normal'),('so_missing','Keep gone clean',8,'owner','[]',0,8,'rule','team:gone','','merge','normal'),('so_orphan','Ask the chief first',9,'owner','[]',0,9,'order','team:ghost','','','')`,
		`INSERT INTO apps(id,name,kind,client_id,client_name,created_at) VALUES('bot1','helper','bot','c','c',1)`,
		// The bot on a team has no repo, so it takes the team's rows at agent level.
		`UPDATE agents SET team_id='crew' WHERE id='bot1'`,
		`INSERT INTO charter_values(level,scope,attr,value,updated_at,updated_by) VALUES('agent','bot1','rules','b',1,'owner')`,
		`INSERT INTO setting_values(key,level,scope,value,revision) VALUES('k','agent','bot1','3',1)`,
		`INSERT INTO skill_node_lists(level,scope,name,action,added_at,added_by) VALUES('agent','bot1','s','remove',1,'owner')`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Stop before the migration that removes orders and rules: this test
	// checks what the teams migration did to them.
	s, err = openStoreWith(path, storeOpen{migrations: migrations[:teamsRemovedMigrations]})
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
		`SELECT COUNT(*) FROM sqlite_master WHERE name='teams' OR name LIKE 'team_owner%' OR name IN ('agents_team','repos_team')`:                                           0,
		`SELECT COUNT(*) FROM pragma_table_info('agents') WHERE name='team_id'`:                                                                                              0,
		`SELECT COUNT(*) FROM pragma_table_info('repos') WHERE name IN ('team_id','held_back')`:                                                                              0,
		`SELECT COUNT(*) FROM charter_values WHERE level='team'`:                                                                                                             0,
		`SELECT COUNT(*) FROM charter_values WHERE level='repo' AND scope='app' AND attr='rules' AND value='x; y'`:                                                           1,
		`SELECT COUNT(*) FROM charter_values WHERE level='repo' AND scope='app' AND attr='work_mode' AND value='own'`:                                                        1,
		`SELECT COUNT(*) FROM charter_values WHERE level='repo' AND scope='lib' AND attr='rules' AND value='x'`:                                                              1,
		`SELECT COUNT(*) FROM charter_values WHERE level='repo' AND scope='lib' AND attr='work_mode' AND value='w'`:                                                          1,
		`SELECT COUNT(*) FROM charter_values WHERE level='repo' AND attr='purpose' AND value='Build the crew' AND scope IN ('app','lib')`:                                    2,
		`SELECT COUNT(*) FROM charter_values WHERE scope='arch'`:                                                                                                             0,
		`SELECT COUNT(*) FROM setting_values WHERE level='team'`:                                                                                                             0,
		`SELECT COUNT(*) FROM setting_values WHERE level='repo' AND scope='app' AND key='k' AND value='2'`:                                                                   1,
		`SELECT COUNT(*) FROM setting_values WHERE level='repo' AND scope='lib' AND key='k' AND value='1'`:                                                                   1,
		`SELECT COUNT(*) FROM skill_node_lists WHERE level='repo' AND scope='app' AND name='s' AND action='remove'`:                                                          1,
		`SELECT COUNT(*) FROM skill_node_lists WHERE level='repo' AND scope='lib' AND name='s' AND action='add'`:                                                             1,
		`SELECT COUNT(*) FROM node_scopes WHERE over_ref GLOB 'team:*'`:                                                                                                      0,
		`SELECT COUNT(*) FROM node_scopes WHERE node='dev' AND kind='merge' AND over_ref IN ('repo:lib','repo:ops') AND note='for the crew' AND set_by='owner' AND set_at=7`: 2,
		`SELECT COUNT(*) FROM node_scopes WHERE node='dev' AND kind='merge' AND over_ref='repo:app' AND note='own note'`:                                                     1,
		`SELECT COUNT(*) FROM node_scopes WHERE node='dev'`:                                                                                                                  4,
		// The bot on team crew has no repo, so the team's rows go to agent level.
		// Its own rule, setting and skill entry win, and rules are united.
		`SELECT COUNT(*) FROM charter_values WHERE level='agent' AND scope='bot1' AND attr='rules' AND value='x; b'`:             1,
		`SELECT COUNT(*) FROM charter_values WHERE level='agent' AND scope='bot1' AND attr='work_mode' AND value='w'`:            1,
		`SELECT COUNT(*) FROM charter_values WHERE level='agent' AND scope='bot1' AND attr='purpose' AND value='Build the crew'`: 1,
		`SELECT COUNT(*) FROM setting_values WHERE level='agent' AND scope='bot1' AND key='k' AND value='3'`:                     1,
		`SELECT COUNT(*) FROM setting_values WHERE level='agent' AND scope='bot1' AND key='m' AND value='2'`:                     1,
		`SELECT COUNT(*) FROM skill_node_lists WHERE level='agent' AND scope='bot1' AND name='s' AND action='remove'`:            1,
		`SELECT COUNT(*) FROM skill_node_lists WHERE level='agent' AND scope='bot1' AND name='t' AND action='add'`:               1,
		// A team rule keeps its force: one live copy per repo, the same words and
		// kind, and the team-scoped original voided.
		`SELECT COUNT(*) FROM standing_orders WHERE area IN ('repo:app','repo:lib') AND text='Clear the build cache' AND kind='rule' AND action='merge' AND category='normal' AND tags='["ops"]' AND pinned=1 AND source='owner' AND voided_at=0`: 2,
		`SELECT COUNT(*) FROM standing_orders WHERE id='so_team' AND voided_at>0 AND void_reason='teams removed: copied to repo areas'`:                                                                                                           1,
		// A team name that is also a repo becomes that repo, and one that is nothing stays for the lead.
		`SELECT COUNT(*) FROM standing_orders WHERE id='so_missing' AND area='repo:gone' AND voided_at=0`: 1,
		`SELECT COUNT(*) FROM standing_orders WHERE id='so_orphan' AND area='team:ghost' AND voided_at=0`: 1,
	} {
		if got := count(query); got != want {
			t.Errorf("%s = %d, want %d", query, got, want)
		}
	}
	// A copied rule is found in the full-text index only when the index
	// stayed in step with the insert.
	if got := count(`SELECT COUNT(*) FROM standing_orders_fts WHERE standing_orders_fts MATCH 'cache'`); got != 3 {
		t.Fatalf("the index finds %d rows for the copied rule, want 3 (the original and two copies)", got)
	}
	if _, err := s.db.Exec(`INSERT INTO standing_orders_fts(standing_orders_fts) VALUES('integrity-check')`); err != nil {
		t.Fatalf("the search index is out of step with the orders: %v", err)
	}
	// The bot triggers named team_id; a revoke must still retire the bot.
	if _, err := s.db.Exec(`UPDATE apps SET revoked_at=2 WHERE id='bot1'`); err != nil {
		t.Fatalf("revoke a bot after the upgrade: %v", err)
	}
	if count(`SELECT tombstone FROM agents WHERE id='bot1'`) != 1 {
		t.Error("revoked bot was not retired")
	}
}

// teamsRemovedMigrations is how many migrations ran when the teams were
// removed (migration 270, the ninth after the baseline's 261).
const teamsRemovedMigrations = 9
