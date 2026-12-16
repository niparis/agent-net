package gateway

import (
	"path/filepath"
	"testing"
)

// The owner's orders and rules moved into charters. The migration deletes
// those rows and leaves every other kind in the same table: the notes and
// the answer rows.
func TestMigrationRemovesOrdersAndRules(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "gateway.db")
	// Open just before the migration that removes them, as a gateway from
	// before that release was.
	s, err := openStoreWith(path, storeOpen{migrations: migrations[:standingOrdersRemovedMigrations]})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO standing_orders(id,text,saved_at,kind) VALUES
		('o1','reply in French',1,'order'),('r1','merge on green',2,'rule'),
		('f1','a fact',3,'fact'),('a1','an answer',4,'answer')`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Stop at that migration: a later one drops the table.
	s, err = openStoreWith(path, storeOpen{migrations: migrations[:standingOrdersRemovedMigrations+1]})
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	defer s.Close()
	rows, err := s.db.Query(`SELECT id FROM standing_orders ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		got = append(got, id)
	}
	if len(got) != 2 || got[0] != "a1" || got[1] != "f1" {
		t.Fatalf("rows after the migration = %v, want only the answer and the fact", got)
	}
}

// standingOrdersRemovedMigrations is how many migrations ran when the orders
// and rules went (migration 273, the eleventh after the baseline's 261).
const standingOrdersRemovedMigrations = 11
