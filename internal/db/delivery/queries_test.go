package delivery

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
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

// noticeTask stores msg as a stored notice to session and links it from the
// task (change, revision, step) under that session.
func noticeTask(t *testing.T, d *storedb.DB, change string, revision int, step, session, msg string) {
	t.Helper()
	if _, err := d.Exec(`INSERT INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
		VALUES(?,'conv','','agent-net',?,'step','body',0,?,1,9999999999999,'stored')`, msg, session, msg); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`UPDATE delivery_step_tasks SET notices=json_object(?,?) WHERE change_id=? AND revision=? AND step=?`,
		session, msg, change, revision, step); err != nil {
		t.Fatal(err)
	}
}

// openTwoStepChange inserts an open change c1 at revision 1 with an unclaimed
// test task and an unclaimed lint task, each with one notice to session s1.
func openTwoStepChange(t *testing.T, d *storedb.DB) {
	t.Helper()
	if _, err := d.Exec(`INSERT INTO delivery_changes(id,project,branch,head_commit,revision,origin,state,created_at)
		VALUES('c1','p','feat/x','abc',1,'{}','open',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO delivery_step_tasks(change_id,revision,step,owner_node,created_at)
		VALUES('c1',1,'test','/caller',1),('c1',1,'lint','/caller',1)`); err != nil {
		t.Fatal(err)
	}
	noticeTask(t, d, "c1", 1, "test", "s1", "m_test")
	noticeTask(t, d, "c1", 1, "lint", "s1", "m_lint")
}

func messageState(t *testing.T, d *storedb.DB, id string) string {
	t.Helper()
	var state string
	if err := d.QueryRow(`SELECT state FROM messages WHERE id=?`, id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func taskCount(t *testing.T, d *storedb.DB, change, step string) int {
	t.Helper()
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM delivery_step_tasks WHERE change_id=? AND step=?`, change, step).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Ending the tasks a new revision no longer keeps removes those tasks and
// expires only their notices. A kept task keeps its notice.
func TestEndUnkeptStepTasksExpiresOnlyTheNoticesOfDeletedTasks(t *testing.T) {
	d := openDB(t)
	openTwoStepChange(t, d)

	if err := EndUnkeptStepTasks(d, "c1", 1, []StepKey{{Step: "test"}}); err != nil {
		t.Fatal(err)
	}
	if n := taskCount(t, d, "c1", "lint"); n != 0 {
		t.Fatalf("lint tasks left = %d; want 0", n)
	}
	if n := taskCount(t, d, "c1", "test"); n != 1 {
		t.Fatalf("kept test tasks = %d; want 1", n)
	}
	if got := messageState(t, d, "m_lint"); got != "expired" {
		t.Fatalf("lint notice state = %q; want expired", got)
	}
	if got := messageState(t, d, "m_test"); got != "stored" {
		t.Fatalf("kept test notice state = %q; want stored", got)
	}
}

// Ending every task of a change removes them all and expires their notices.
// Another change's notices stay stored.
func TestEndChangeTasksExpiresNoticesOfThatChangeOnly(t *testing.T) {
	d := openDB(t)
	openTwoStepChange(t, d)
	claimTest(t, d, "c2", "def", "feat/y", "s1", 2)
	noticeTask(t, d, "c2", 1, "test", "s1", "m_other")

	if err := EndChangeTasks(d, "c1"); err != nil {
		t.Fatal(err)
	}
	if n := taskCount(t, d, "c1", "test") + taskCount(t, d, "c1", "lint"); n != 0 {
		t.Fatalf("c1 tasks left = %d; want 0", n)
	}
	for _, id := range []string{"m_test", "m_lint"} {
		if got := messageState(t, d, id); got != "expired" {
			t.Fatalf("%s state = %q; want expired", id, got)
		}
	}
	if got := messageState(t, d, "m_other"); got != "stored" {
		t.Fatalf("c2 notice state = %q; want stored", got)
	}
}

// StepNoticeRecorded is true only for the step and the session that the
// notice went to.
func TestStepNoticeRecordedMatchesTheNoticedSession(t *testing.T) {
	d := openDB(t)
	openTwoStepChange(t, d)

	cases := []struct {
		name    string
		step    string
		session string
		want    bool
	}{
		{"noticed session and step", "test", "s1", true},
		{"other session", "test", "s2", false},
		{"other step", "lint", "s2", false},
	}
	for _, c := range cases {
		got, err := StepNoticeRecorded(d, "c1", 1, c.step, "", false, c.session)
		if err != nil {
			t.Fatal(err)
		}
		if got != c.want {
			t.Fatalf("%s: recorded = %v; want %v", c.name, got, c.want)
		}
	}
}

func explainPlan(t *testing.T, d *storedb.DB, query string, args ...any) string {
	t.Helper()
	rows, err := d.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explain %q: %v", query, err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, " | ")
}

type recordingQuerier struct {
	q     *storedb.DB
	query string
	args  []any
}

func (r *recordingQuerier) QueryRow(query string, args ...any) *sql.Row {
	r.query, r.args = query, args
	return r.q.QueryRow(query, args...)
}

func (r *recordingQuerier) Query(query string, args ...any) (*sql.Rows, error) {
	r.query, r.args = query, args
	return r.q.Query(query, args...)
}

func TestRecentStepNoticeUsesRecipientIndexAndMatchesSameRows(t *testing.T) {
	d := openDB(t)
	ctx := context.Background()
	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	// Many step notices for other sessions, so seeking by sender+idem_key walks all history.
	if _, err := tx.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<=500)
		INSERT INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
		SELECT 'other-'||i, 'c-'||i, '', 'agent-net', 's_other_'||(i%20), 'notification', 'b', 0, 'step_'||i, 1000+i, 999999, 'delivered' FROM n`); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state) VALUES
		('m_recent','c','','agent-net','s_recent','notification','b',0,'step_r',200,999999,'delivered'),
		('m_old','c','','agent-net','s_old','notification','b',0,'step_o',199,999999,'delivered'),
		('m_exp','c','','agent-net','s_exp','notification','b',0,'step_e',250,999999,'expired'),
		('m_other_rec','c','','agent-net','s_someone','notification','b',0,'step_sr',250,999999,'delivered'),
		('m_other_sender','c','','human','s_sender','notification','b',0,'step_ss',250,999999,'delivered'),
		('m_non_step','c','','agent-net','s_nonstep','notification','b',0,'other_1',250,999999,'delivered')`); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	plan := explainPlan(t, d, recentStepNotice, "s_recent", int64(200))
	if !strings.Contains(plan, "messages_recipient") {
		t.Errorf("RecentStepNotice plan did not use messages_recipient: %s", plan)
	}
	if strings.Contains(plan, "sqlite_autoindex_messages_2") {
		t.Errorf("RecentStepNotice plan still walks sender/idem_key index: %s", plan)
	}

	q := New(d)
	cases := []struct {
		name      string
		recipient string
		since     int64
		want      bool
	}{
		{"recent", "s_recent", 200, true},
		{"too old", "s_old", 200, false},
		{"expired", "s_exp", 200, false},
		{"other recipient", "s_none", 200, false},
		{"other sender", "s_sender", 200, false},
		{"non-step key", "s_nonstep", 200, false},
	}
	for _, c := range cases {
		got, err := q.RecentStepNotice(ctx, RecentStepNoticeParams{Recipient: c.recipient, Since: c.since})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestStepNoticeCurrentUsesMessagePrimaryKeyAndMatchesSameRows(t *testing.T) {
	d := openDB(t)
	openTwoStepChange(t, d)
	if _, err := d.Exec(`INSERT INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state) VALUES
		('m_disp','conv','','agent-net','s1','step','b',0,'step_d',1,999,'dispatched'),
		('m_fail','conv','','agent-net','s1','step','b',0,'step_f',1,999,'failed'),
		('m_exp','conv','','agent-net','s1','step','b',0,'step_e',1,999,'expired');
		INSERT INTO delivery_changes(id,project,branch,head_commit,revision,origin,state,created_at)
		VALUES('c_done','p','feat/done','abc',1,'{}','done',1);
		INSERT INTO delivery_step_tasks(change_id,revision,step,owner_node,claimed_by,notices,created_at)
		VALUES('c1',1,'review','/caller','','{"s1":"m_disp"}',1),
		      ('c1',1,'accept','/caller','s2','{"s1":"m_fail"}',1),
		      ('c_done',1,'test','/caller','','{"s1":"m_exp"}',1);`); err != nil {
		t.Fatal(err)
	}

	rec := &recordingQuerier{q: d}
	got, err := StepNoticeCurrent(rec, "m_test")
	if err != nil || !got {
		t.Fatalf("live stored notice: got %v, %v; want true", got, err)
	}
	plan := explainPlan(t, d, rec.query, rec.args...)
	if !strings.Contains(plan, "sqlite_autoindex_messages_1") {
		t.Errorf("StepNoticeCurrent plan did not seek message primary key: %s", plan)
	}
	if strings.Contains(plan, "messages_state") {
		t.Errorf("StepNoticeCurrent plan still walks messages_state: %s", plan)
	}

	cases := []struct {
		name string
		id   string
		want bool
	}{
		{"live stored", "m_test", true},
		{"live dispatched", "m_disp", true},
		{"claimed by other session", "m_fail", false},
		{"expired on done change", "m_exp", false},
		{"missing id", "m_missing", false},
	}
	for _, c := range cases {
		got, err := StepNoticeCurrent(d, c.id)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
