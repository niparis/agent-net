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
	clearListChangesCache(s)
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

func TestListChangesBatchesCallerAvailability(t *testing.T) {
	s, _ := newTestStore(t)
	fillListChangesBench(t, s, 100)
	node, _, err := s.CreateNode("fixture", "linux")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertSession(node, protocol.SessionInfo{SessionID: "s_bench_caller", Harness: "claude", NativeID: "caller"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO delivery_step_tasks (change_id,revision,step,for_step,after_merge,owner_node,created_at)
		SELECT id,revision,'accept','',0,'/caller',created_at FROM delivery_changes`); err != nil {
		t.Fatal(err)
	}
	checkListAvailability(t, s, protocol.OwnerCaller)
}

func TestListChangesBatchesMergerAvailability(t *testing.T) {
	s, _ := newTestStore(t)
	fillListChangesBench(t, s, 100)
	node, _, err := s.CreateNode("fixture", "linux")
	if err != nil {
		t.Fatal(err)
	}
	merger, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "merger"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO repos(id,display_name,created_at,updated_at,merger_session) VALUES('proj00','proj00',0,0,?)`, merger); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO delivery_step_tasks (change_id,revision,step,for_step,after_merge,owner_node,created_at)
		SELECT id,revision,'accept','',0,'/merger',created_at FROM delivery_changes`); err != nil {
		t.Fatal(err)
	}
	checkListAvailability(t, s, protocol.OwnerMerger)
}

func TestListChangesBatchesDelegateAvailability(t *testing.T) {
	s, _ := newTestStore(t)
	fillListChangesBench(t, s, 100)
	node, _, err := s.CreateNode("fixture", "linux")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "delegate", Repo: protocol.RepoInfo{Project: "approver"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteSettings([]SettingsChange{{Key: "delivery.merge_authority", Level: "network", Scope: "network", Value: settingValue(`"delegated"`)}}, "owner", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO delivery_step_tasks (change_id,revision,step,for_step,after_merge,owner_node,created_at)
		SELECT id,revision,'approve','merge',0,'/delegate',created_at FROM delivery_changes`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE delivery_step_tasks SET delegates='["approver"]' WHERE step='approve' AND for_step='merge' AND change_id IN (SELECT id FROM delivery_changes WHERE project='proj00')`); err != nil {
		t.Fatal(err)
	}
	checkListAvailability(t, s, protocol.OwnerDelegate)
}

func TestListChangesMatchesMergerCallerLead(t *testing.T) {
	r := newMergerCallerRig(t)
	page, err := r.s.ListChanges(protocol.ChangeListRequest{State: protocol.ChangeListAny})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Changes) != 1 {
		t.Fatalf("got %d changes, want 1", len(page.Changes))
	}
	got := page.Changes[0]
	p, err := r.s.deliveryPipeline(got.Change.Project)
	if err != nil {
		t.Fatal(err)
	}
	want, err := r.s.changeView(got.Change, p, false)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(want)
	if string(a) != string(b) {
		t.Fatalf("merger caller view differs: %s != %s", a, b)
	}
}

func checkListAvailability(t *testing.T, s *Store, kind string) {
	t.Helper()
	q := protocol.ChangeListRequest{Limit: 100}
	if _, err := s.ListChanges(q); err != nil {
		t.Fatal(err)
	}
	clearListChangesCache(s)
	count := 0
	s.connector.SetObserver(func(sqlitecache.Statement) { count++ })
	page, err := s.ListChanges(q)
	s.connector.SetObserver(nil)
	if err != nil {
		t.Fatal(err)
	}
	if count > 30 {
		t.Fatalf("100 %s tasks used %d SQL statements, want at most 30", kind, count)
	}
	seen := 0
	for _, got := range page.Changes {
		for _, step := range got.Steps {
			if step.Owner.Kind == kind && (step.State == protocol.StepStateNeedsOwner || step.State == protocol.StepStateWaiting || step.State == protocol.StepStateReady) {
				seen++
				break
			}
		}
		p, err := s.deliveryPipeline(got.Change.Project)
		if err != nil {
			t.Fatal(err)
		}
		want, err := s.changeView(got.Change, p, false)
		if err != nil {
			t.Fatal(err)
		}
		a, _ := json.Marshal(got)
		b, _ := json.Marshal(want)
		if string(a) != string(b) {
			t.Fatalf("%s view differs for %s: %s != %s", kind, got.Change.ID, a, b)
		}
	}
	if seen != 100 {
		t.Fatalf("%s availability was present in %d views, want 100", kind, seen)
	}
}

func TestListChangesCacheSurvivesUnrelatedWrites(t *testing.T) {
	s, _ := newTestStore(t)
	fillListChangesBench(t, s, 1)
	q := protocol.ChangeListRequest{Limit: 25}
	first, err := s.ListChanges(q)
	if err != nil {
		t.Fatal(err)
	}
	first.Changes[0].Change.Title = "changed by caller"
	if _, err := s.db.Exec(`INSERT INTO events(at,kind) VALUES(1,'test')`); err != nil {
		t.Fatal(err)
	}
	queries := 0
	s.connector.SetObserver(func(sqlitecache.Statement) { queries++ })
	again, err := s.ListChanges(q)
	s.connector.SetObserver(nil)
	if err != nil {
		t.Fatal(err)
	}
	if queries != 0 {
		t.Fatalf("unrelated event caused %d SQL queries", queries)
	}
	if again.Changes[0].Change.Title == "changed by caller" {
		t.Fatal("caller modified cached change")
	}
}

func TestDeliveryWriteInvalidatesOnlyDependentCaches(t *testing.T) {
	s, _ := newTestStore(t)
	fillListChangesBench(t, s, 1)
	q := protocol.ChangeListRequest{Limit: 25}
	if _, err := s.Graph(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ListChanges(q); err != nil {
		t.Fatal(err)
	}
	for _, write := range []struct{ table, query string }{
		{"delivery_changes", `UPDATE delivery_changes SET title='updated'`},
		{"delivery_revisions", `UPDATE delivery_revisions SET handback_check='{"status":"passed"}'`},
		{"delivery_evidence", `INSERT INTO delivery_evidence(change_id,revision,step,after_merge,result,commit_hash,fields,by_session,at) SELECT id,revision,'accept',0,'pass',head_commit,'{}','s_test',created_at FROM delivery_changes`},
		{"delivery_step_tasks", `UPDATE delivery_step_tasks SET claimed_by='s_test' WHERE step='review'`},
	} {
		if _, err := s.db.Exec(write.query); err != nil {
			t.Fatalf("write %s: %v", write.table, err)
		}
		if n := statements(s, func() { _, _ = s.Graph() }); n != 0 {
			t.Fatalf("%s invalidated graph: %d SQL queries", write.table, n)
		}
		var err error
		n := statements(s, func() { _, err = s.ListChanges(q) })
		if err != nil {
			t.Fatalf("reload after %s: %v", write.table, err)
		}
		if n == 0 {
			t.Fatalf("%s did not invalidate change list", write.table)
		}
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
