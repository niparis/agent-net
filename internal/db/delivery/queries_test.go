package delivery

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	storedb "github.com/niparis/agent-net/internal/db"
)

// openDB migrates a new store file in a temp dir, so a test never touches the
// real gateway database.
func openDB(t *testing.T) *storedb.DB {
	t.Helper()
	d, err := storedb.Open(filepath.Join(t.TempDir(), "gateway.db"), storedb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if err := d.Migrate(storedb.Migrations()); err != nil {
		t.Fatal(err)
	}
	return d
}

// claimTest inserts an open change at head with one test step claimed by
// session at created.
func claimTest(t *testing.T, d *storedb.DB, change, head, branch, session string, created int64) {
	t.Helper()
	if _, err := d.Exec(`INSERT INTO delivery_changes(id,project,branch,head_commit,revision,origin,state,created_at)
		VALUES(?,'p',?,?,1,'{}','open',?)`, change, branch, head, created); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO delivery_step_tasks(change_id,revision,step,owner_node,claimed_by,created_at)
		VALUES(?,1,'test','/caller',?,?)`, change, session, created); err != nil {
		t.Fatal(err)
	}
}

func TestClaimedTestTaskPrefersTheRunsCommit(t *testing.T) {
	d := openDB(t)
	ctx := context.Background()
	claimTest(t, d, "c_old", "abc", "feat/old", "s1", 1)
	claimTest(t, d, "c_new", "def", "feat/new", "s1", 2)
	q := New(d)

	// The claim on the run's own commit wins, even though the other is newer.
	got, err := q.ClaimedTestTask(ctx, ClaimedTestTaskParams{HeadCommit: "abc", Session: "s1", Step: "test", State: "open"})
	if err != nil || got.ChangeID != "c_old" {
		t.Fatalf("commit abc: got %+v, %v; want c_old", got, err)
	}
	// With no commit match, the newest claim wins.
	got, err = q.ClaimedTestTask(ctx, ClaimedTestTaskParams{HeadCommit: "zzz", Session: "s1", Step: "test", State: "open"})
	if err != nil || got.ChangeID != "c_new" {
		t.Fatalf("no match: got %+v, %v; want c_new", got, err)
	}
	// A session with no claim gets no row, which the store reads as not claimed.
	_, err = q.ClaimedTestTask(ctx, ClaimedTestTaskParams{HeadCommit: "abc", Session: "s2", Step: "test", State: "open"})
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unclaimed session: err = %v; want sql.ErrNoRows", err)
	}
}

func TestTestRunsOfRevisionKeepsOnlyFailures(t *testing.T) {
	d := openDB(t)
	ctx := context.Background()
	claimTest(t, d, "c1", "abc", "feat/one", "s1", 1)
	for i, exit := range []int{0, 1, 0, 2} {
		if _, err := d.Exec(`INSERT INTO delivery_test_runs(id,change_id,revision,session,command,exit_code,duration_ms,started_at,at)
			VALUES(?,'c1',1,'s1',?,?,0,0,0)`, fmt.Sprintf("tr%d", i), fmt.Sprintf("cmd%c", 'a'+i), exit); err != nil {
			t.Fatal(err)
		}
	}
	q := New(d)

	all, err := q.TestRunsOfRevision(ctx, TestRunsOfRevisionParams{ChangeID: "c1", Revision: 1, FailedOnly: 0})
	if err != nil || len(all) != 4 || all[0].Command != "cmda" || all[3].Command != "cmdd" {
		t.Fatalf("all runs: %+v, %v; want four runs in recorded order", all, err)
	}
	failed, err := q.TestRunsOfRevision(ctx, TestRunsOfRevisionParams{ChangeID: "c1", Revision: 1, FailedOnly: 1})
	if err != nil || len(failed) != 2 || failed[0].Command != "cmdb" || failed[1].Command != "cmdd" {
		t.Fatalf("failed runs: %+v, %v; want cmdb and cmdd", failed, err)
	}
}

// The claimed flag comes back as 0 or 1, so the gateway can count it as a number.
func TestMergeQueueWaitsReportsClaimedAsZeroOrOne(t *testing.T) {
	d := openDB(t)
	claimTest(t, d, "c1", "abc", "feat/one", "s1", 1)
	claimTest(t, d, "c2", "def", "feat/two", "", 2)
	for _, change := range []string{"c1", "c2"} {
		if _, err := d.Exec(`UPDATE delivery_step_tasks SET owner_node='/merger' WHERE change_id=?`, change); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := New(d).MergeQueueWaits(context.Background(), "p")
	if err != nil {
		t.Fatal(err)
	}
	claimed := map[string]int64{}
	for _, r := range rows {
		claimed[r.Project] += r.Claimed
	}
	if len(rows) != 2 || claimed["p"] != 1 {
		t.Fatalf("rows = %+v; want two tasks of project p, one claimed", rows)
	}
}

// A run with no session on its origin has no session to count, so it is left out.
func TestFailedStepCountsLeaveOutChangesWithoutASession(t *testing.T) {
	d := openDB(t)
	ctx := context.Background()
	for _, c := range []struct{ id, origin string }{{"c1", `{"session_id":"s1"}`}, {"c2", `{}`}} {
		if _, err := d.Exec(`INSERT INTO delivery_changes(id,project,branch,head_commit,revision,origin,state,created_at)
			VALUES(?,'p',?,'abc',1,?,'open',1)`, c.id, "feat/"+c.id, c.origin); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(`INSERT INTO delivery_evidence(change_id,revision,step,result,commit_hash,by_session,at)
			VALUES(?,1,'test','fail','abc','s9',1)`, c.id); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := New(d).FailedStepCountsByOrigin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].SessionID != "s1" || rows[0].Step != "test" || rows[0].Failures != 1 {
		t.Fatalf("rows = %+v; want one failed test step for s1", rows)
	}
}
