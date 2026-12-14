package gateway

import (
	"encoding/json"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/sqlitecache"
)

func TestListChangesUsesBoundedQueriesForFixture(t *testing.T) {
	s, _ := newTestStore(t)
	fillListChangesBench(t, s, 100)
	q := protocol.ChangeListRequest{Limit: 100}
	if _, err := s.ListChanges(q); err != nil {
		t.Fatal(err)
	}
	queries := map[string]int{}
	s.connector.SetObserver(func(st sqlitecache.Statement) { queries[st.Query]++ })
	_, err := s.ListChanges(q)
	s.connector.SetObserver(nil)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, n := range queries {
		count += n
	}
	if count > 30 {
		t.Fatalf("got %d SQL statements, want at most 30: %v", count, queries)
	}
}

func TestListChangesMatchesIndividualViews(t *testing.T) {
	s, _ := newTestStore(t)
	fillListChangesBench(t, s, 5)
	if _, err := s.db.Exec(`UPDATE delivery_changes SET state='merged' WHERE id='ch_bench00000001'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE delivery_changes SET state='done' WHERE id='ch_bench00000002'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE delivery_changes SET state='stopped' WHERE id='ch_bench00000003'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE delivery_step_tasks SET waiting_at=?,waiting_reason='external dependency' WHERE change_id='ch_bench00000000' AND step='review'`, s.now().Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE delivery_step_tasks SET claimed_by='s_test_claimant' WHERE change_id='ch_bench00000004' AND step='review'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE delivery_revisions SET handback_check='{"status":"passed"}' WHERE change_id='ch_bench00000004' AND number=3`); err != nil {
		t.Fatal(err)
	}
	page, err := s.ListChanges(protocol.ChangeListRequest{State: protocol.ChangeListAny})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Changes) != 5 {
		t.Fatalf("got %d changes, want 5", len(page.Changes))
	}
	for _, got := range page.Changes {
		p, err := s.deliveryPipeline(got.Change.Project)
		if err != nil {
			t.Fatal(err)
		}
		want, err := s.changeView(got.Change, p, false)
		if err != nil {
			t.Fatal(err)
		}
		gotJSON, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		wantJSON, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("%s: list view %s differs from individual view %s", got.Change.ID, gotJSON, wantJSON)
		}
	}
}
