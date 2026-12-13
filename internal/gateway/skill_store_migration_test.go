package gateway

import (
	"path/filepath"
	"testing"
)

// The gateway keeps no skill store. A file made by the baseline schema holds
// the four skill tables and their rows; after the migration the tables and
// their indexes are gone, and the rest of the file stays usable.
func TestMigrationRemovesTheSkillStore(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "gateway.db")
	s, err := openStoreWith(path, storeOpen{migrations: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO skill_archive(name,version,hash,content,added_at,in_use) VALUES('alpha',1,'h',x'00',1,1)`,
		`INSERT INTO skill_archive_blocks(name,hash,actor,at) VALUES('alpha','h','owner',1)`,
		`INSERT INTO skill_node_lists(level,scope,name,action,added_by,added_at) VALUES('repo','shop','alpha','add','owner',1)`,
		`INSERT INTO skill_changes(id,kind,action,name,version,actor,at) VALUES('c1','archive','add','alpha',1,'owner',1)`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = openStoreWith(path, storeOpen{migrations: migrations[:skillStoreRemovedMigrations+1]})
	if err != nil {
		t.Fatalf("upgrade a file that held the skill store: %v", err)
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
	if got := count(`SELECT COUNT(*) FROM sqlite_master WHERE name IN
		('skill_archive','skill_archive_blocks','skill_changes','skill_node_lists',
		 'skill_archive_content','skill_archive_live','skill_archive_in_use','skill_node_lists_node')`); got != 0 {
		t.Fatalf("%d skill store tables or indexes remain", got)
	}
	if got := count(`SELECT COUNT(*) FROM sessions`); got != 0 {
		t.Fatalf("the rest of the file changed: %d sessions", got)
	}
	// A fresh file has no skill store either.
	fresh, err := openStoreWith(filepath.Join(t.TempDir(), "fresh.db"), storeOpen{})
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	var n int
	if err := fresh.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name LIKE 'skill_%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("a fresh file has %d skill tables or indexes", n)
	}
}

// skillStoreRemovedMigrations is how many migrations ran when the skill store
// was removed (migration 274, the twelfth after the baseline's 261).
const skillStoreRemovedMigrations = 12
