package gateway

import (
	"encoding/json"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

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
