package workers

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	storedb "github.com/niparis/agent-net/internal/db"
	"github.com/niparis/agent-net/internal/db/dbtest"
	"github.com/niparis/agent-net/internal/protocol"
)

// The store hands its own connection to this package, so both the engine and a
// transaction must be a DBTX.
var (
	_ DBTX = (*storedb.DB)(nil)
	_ DBTX = (*sql.Tx)(nil)
)

// openTestDB opens a temp database with the real schema.
func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "workers.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, step := range append([]string{storedb.Baseline()}, storedb.Migrations()...) {
		if _, err := db.Exec(step); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

// The hand-written column list of the pick insert must match the table, in
// order: sqlc checks every static statement against the schema, and this is
// the one it cannot check.
func TestPickRowColumnsMatchTheTable(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	rows, err := db.Query(`SELECT name FROM pragma_table_info('pick_candidates') ORDER BY cid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var table []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		table = append(table, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(strings.Split(pickRowColumns, ","), "\n")
	want := strings.Join(table, "\n")
	if got != want {
		t.Fatalf("pick insert columns differ from the table: %s", dbtest.FirstDiff(got, want))
	}
}

// The pick insert writes what the store's own reader reads back: the position,
// the name, the pace figures and the two reasons.
func TestInsertPickRowsRoundTrip(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	room := 0.25
	rows := []protocol.PickCandidate{
		{Name: "pi m", Rule: protocol.PickRuleLevel},
		{Name: "claude n", Rule: protocol.PickRuleCell, PaceRoom: &room, PaceFactor: 1.5,
			SkippedReason: "quota", LeftOutReason: "paused"},
	}
	if err := InsertPickRows(db, "run_1", rows); err != nil {
		t.Fatal(err)
	}
	got, err := PickCandidateQuotaRows(db, "run_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("rows = %+v, want 2", got)
	}
	if got[0].Name != "pi m" || got[0].PaceRoom.Valid {
		t.Fatalf("level row = %+v, want its name and no pace room", got[0])
	}
	if got[1].Pos != 1 || got[1].Name != "claude n" || !got[1].PaceRoom.Valid || got[1].PaceRoom.Float64 != room ||
		got[1].PaceFactor != 1.5 || got[1].SkippedReason != "quota" || got[1].LeftOutReason != "paused" {
		t.Fatalf("second row = %+v", got[1])
	}
}

// A session's usage is its largest running total per kind, and asking for one
// session leaves the others out.
func TestWorkerUsageKeepsTheLargestTotal(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	for _, r := range []struct {
		session string
		in, out int
	}{{"s_a", 100, 10}, {"s_a", 250, 40}, {"s_b", 7, 1}} {
		if _, err := db.Exec(`INSERT INTO worker_runs(node_id,session_id,harness,outcome,ended_at,usage_in,usage_out)
			VALUES('n',?,'pi','complete',1,?,?)`, r.session, r.in, r.out); err != nil {
			t.Fatal(err)
		}
	}
	all, err := WorkerUsage(db, nil)
	if err != nil || len(all) != 2 {
		t.Fatalf("WorkerUsage all = %+v, %v", all, err)
	}
	one, err := WorkerUsage(db, []string{"s_a"})
	if err != nil || len(one) != 1 {
		t.Fatalf("WorkerUsage(s_a) = %+v, %v", one, err)
	}
	if one[0].Session != "s_a" || one[0].Tokens.In != 250 || one[0].Tokens.Out != 40 {
		t.Fatalf("usage of s_a = %+v, want its largest total", one[0])
	}
}

// A session's usage object comes back as its JSON text, so the caller reads
// the token figures it stored.
func TestSessionUsageJSONReadsTheUsageObject(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	if _, err := db.Exec(`INSERT INTO sessions(id,node_id,harness,native_id,last_seen,worker)
		VALUES('s_a','n','pi','n_a',0,'{"usage":{"in":12,"out":3}}')`); err != nil {
		t.Fatal(err)
	}
	raw, err := SessionUsageJSON(db, "s_a")
	if err != nil {
		t.Fatal(err)
	}
	var usage protocol.RunTokens
	if err := json.Unmarshal([]byte(raw), &usage); err != nil {
		t.Fatalf("usage text %q: %v", raw, err)
	}
	if usage.In != 12 || usage.Out != 3 {
		t.Fatalf("usage = %+v, want 12 in and 3 out", usage)
	}
}

// A notice with the same sender and idempotency key is stored once, and only
// the first write says it stored the row.
func TestNoticeInsertIgnoreReportsTheFirstWriteOnly(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	m := protocol.Message{ID: "m_1", ConversationID: "c_1", From: "agent-net", To: "s_1",
		Type: protocol.TypeNotification, Body: "hello", IdempotencyKey: "notstarted:r_1",
		CreatedAt: now, ExpiresAt: now.Add(time.Hour), State: protocol.StateStored}
	stored, err := InsertNoticeIgnore(db, m)
	if err != nil || !stored {
		t.Fatalf("first insert = %v, %v, want stored", stored, err)
	}
	m.ID = "m_2"
	stored, err = InsertNoticeIgnore(db, m)
	if err != nil || stored {
		t.Fatalf("second insert = %v, %v, want a no-op", stored, err)
	}
}

// A known cause is never replaced by a later one.
func TestSetRunCauseKeepsTheFirstKnownCause(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	if _, err := db.Exec(`INSERT INTO worker_runs(node_id,session_id,harness,outcome,ended_at,cause)
		VALUES('n','s_a','pi','failed',1,'unknown')`); err != nil {
		t.Fatal(err)
	}
	if err := SetRunCause(db, "s_a", protocol.CauseTestFailure); err != nil {
		t.Fatal(err)
	}
	if err := SetRunCause(db, "s_a", protocol.CauseBriefDefect); err != nil {
		t.Fatal(err)
	}
	causes, err := LatestCauses(db, []string{"s_a"})
	if err != nil || len(causes) != 1 {
		t.Fatalf("LatestCauses = %+v, %v", causes, err)
	}
	if causes[0].Cause != protocol.CauseTestFailure {
		t.Fatalf("cause = %q, want the first known one", causes[0].Cause)
	}
}

// insertTestSession adds a session row with the columns these reads need.
func insertTestSession(t *testing.T, db *sql.DB, id, harness, worker, model string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO sessions(id,node_id,harness,native_id,last_seen,worker,model)
		VALUES(?,?,?,?,0,?,?)`, id, "n_1", harness, id+"_native", worker, model); err != nil {
		t.Fatal(err)
	}
}

// A queued start keeps its place: the position, the next row to drain, and the
// delete that sees whether it was still there.
func TestQueuedStartsKeepTheirPlace(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	for i, id := range []string{"q_a", "q_b"} {
		n, err := EnqueueQueuedStart(db, QueuedStartInsert{ID: id, Caller: "n_1", Owner: "s_owner",
			Request: `{"project":"p"}`, CreatedAt: int64(i + 1)})
		if err != nil || n != 1 {
			t.Fatalf("enqueue %s = %d, %v, want one row", id, n, err)
		}
	}
	// A repeat write of the same id is a no-op.
	if n, err := EnqueueQueuedStart(db, QueuedStartInsert{ID: "q_a", Caller: "n_1", Owner: "s_owner",
		Request: `{"project":"p"}`, CreatedAt: 9}); err != nil || n != 0 {
		t.Fatalf("repeat enqueue = %d, %v, want a no-op", n, err)
	}
	if count, err := QueuedStartCount(db); err != nil || count != 2 {
		t.Fatalf("count = %d, %v, want 2", count, err)
	}
	if pos, err := QueuedStartPosition(db, "q_b"); err != nil || pos != 2 {
		t.Fatalf("position of q_b = %d, %v, want 2", pos, err)
	}
	first, err := NextQueuedStart(db, 0)
	if err != nil || first.ID != "q_a" {
		t.Fatalf("first = %+v, %v", first, err)
	}
	second, err := NextQueuedStart(db, first.Seq)
	if err != nil || second.ID != "q_b" {
		t.Fatalf("second = %+v, %v", second, err)
	}
	if owner, err := QueueOwner(db, "q_a"); err != nil || owner != "s_owner" {
		t.Fatalf("owner = %q, %v", owner, err)
	}
	all, err := QueuedStarts(db)
	if err != nil || len(all) != 2 || all[0].ID != "q_a" || all[1].CreatedAt != 2 {
		t.Fatalf("queued = %+v, %v", all, err)
	}
	if requests, err := QueuedRequestsBefore(db, second.Seq); err != nil || len(requests) != 1 || requests[0] != `{"project":"p"}` {
		t.Fatalf("requests before q_b = %+v, %v", requests, err)
	}
	if removed, err := DeleteQueuedStart(db, "q_a"); err != nil || !removed {
		t.Fatalf("delete = %v, %v, want removed", removed, err)
	}
	if removed, err := DeleteQueuedStart(db, "q_a"); err != nil || removed {
		t.Fatalf("second delete = %v, %v, want gone", removed, err)
	}
	if pos, err := QueuedStartPosition(db, "q_b"); err != nil || pos != 1 {
		t.Fatalf("position after delete = %d, %v, want 1", pos, err)
	}
}

// A stop ends the queued restarts of its session, and leaves the rest.
func TestDropQueuedStartsAfterEndsTheRestartsOfOneSession(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	for i, body := range []string{
		`{"after":"s_a","resume":true}`,
		`{"after":"s_a","resume":true}`,
		`{"after":"s_b","resume":true}`,
		`{}`,
	} {
		if _, err := EnqueueQueuedStart(db, QueuedStartInsert{ID: "q_" + strconv.Itoa(i), Caller: "n_1",
			Owner: "s_owner", Request: body, CreatedAt: 1}); err != nil {
			t.Fatal(err)
		}
	}
	n, err := DropQueuedStartsAfter(db, "s_a")
	if err != nil || n != 2 {
		t.Fatalf("drop = %d, %v, want 2", n, err)
	}
	if count, err := QueuedStartCount(db); err != nil || count != 2 {
		t.Fatalf("left = %d, %v, want 2", count, err)
	}
	if n, err := CountQueuedResume(db, "s_a"); err != nil || n != 0 {
		t.Fatalf("resume of s_a = %d, %v, want none", n, err)
	}
	if n, err := CountQueuedResume(db, "s_b"); err != nil || n != 1 {
		t.Fatalf("resume of s_b = %d, %v, want one", n, err)
	}
}

// A run takes the agent of the tracked start that became its session, and falls
// back to the caller session's agent, not the worker session's.
func TestInsertWorkerRunRecordsTheAgentOfItsStart(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	for _, agent := range []string{"ag_start", "ag_worker", "ag_caller"} {
		if _, err := db.Exec(`INSERT INTO agents(id,display_name,created_at,updated_at) VALUES(?,'a',0,0)`, agent); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO sessions(id,node_id,harness,native_id,last_seen,worker,agent_id)
		VALUES('s_worker','n_1','pi','n_w',0,'{"owner":"s_caller"}','ag_worker'),
		('s_caller','n_1','pi','n_c',0,'','ag_caller')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO worker_starts(ref,node_id,owner,created_at,caller_agent_id)
		VALUES('r_1','n_1','s_caller',1,'ag_start')`); err != nil {
		t.Fatal(err)
	}
	run := WorkerRunInsert{NodeID: "n_1", SessionID: "s_worker", Harness: "pi", Model: "m", Outcome: "complete",
		EndedAt: 10, Caller: "s_caller", CallerSessionID: "s_caller", Cause: "unknown"}
	if err := InsertWorkerRun(db, run); err != nil {
		t.Fatal(err)
	}
	// The start carries the agent only when its session and owner match.
	if _, err := db.Exec(`UPDATE worker_starts SET session_id='s_worker' WHERE ref='r_1'`); err != nil {
		t.Fatal(err)
	}
	if err := InsertWorkerRun(db, run); err != nil {
		t.Fatal(err)
	}
	var bound, fallback string
	if err := db.QueryRow(`SELECT caller_agent_id FROM worker_runs ORDER BY id LIMIT 1`).Scan(&fallback); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT caller_agent_id FROM worker_runs ORDER BY id DESC LIMIT 1`).Scan(&bound); err != nil {
		t.Fatal(err)
	}
	if fallback != "ag_caller" || bound != "ag_start" {
		t.Fatalf("agents = %q then %q, want the caller's then the start's", fallback, bound)
	}
}

// The active flag of a session is cleared only by the run generation that set it.
func TestClearWorkerRunActiveOnlyMatchesTheGeneration(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	if _, err := db.Exec(`INSERT INTO sessions(id,node_id,harness,native_id,last_seen,worker,worker_run_active,worker_run_generation)
		VALUES('s_w','n_1','pi','n_w',0,'{}',1,3)`); err != nil {
		t.Fatal(err)
	}
	if err := ClearWorkerRunActive(db, "s_w", "n_1", 2); err != nil {
		t.Fatal(err)
	}
	var active int
	if err := db.QueryRow(`SELECT worker_run_active FROM sessions WHERE id='s_w'`).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if active != 1 {
		t.Fatalf("active after another generation = %d, want 1", active)
	}
	if err := ClearWorkerRunActive(db, "s_w", "n_1", 3); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT worker_run_active FROM sessions WHERE id='s_w'`).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if active != 0 {
		t.Fatalf("active after its generation = %d, want 0", active)
	}
}

// The recent failure reads see only the rows of their window.
func TestRecentFailureReadsSeeOnlyTheirWindow(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	for _, r := range []struct {
		model      string
		outcome    string
		early      int
		difficulty string
		endedAt    int64
	}{
		{"m_1", protocol.OutcomeFailed, 0, "", 100},
		{"m_2", protocol.OutcomeFailed, 0, "", 10},
		{"m_3", protocol.OutcomeComplete, 1, "hard", 100},
	} {
		if _, err := db.Exec(`INSERT INTO worker_runs(node_id,session_id,harness,model,outcome,ended_at,early_quit,difficulty)
			VALUES('n_1','s_1','pi',?,?,?,?,?)`, r.model, r.outcome, r.endedAt, r.early, r.difficulty); err != nil {
			t.Fatal(err)
		}
	}
	failed, err := FailedRunModels(db, "n_1", "pi", protocol.OutcomeFailed, 50)
	if err != nil || len(failed) != 1 || failed[0] != "m_1" {
		t.Fatalf("failed = %+v, %v, want m_1 only", failed, err)
	}
	early, err := EarlyQuitLevels(db, "n_1", 50)
	if err != nil || len(early) != 1 || early[0].Model != "m_3" || early[0].Difficulty != "hard" {
		t.Fatalf("early quits = %+v, %v", early, err)
	}
}

// The defect facts of a session come from its runs: the latest run's ID and
// model, and the first run that named a caller and a difficulty.
func TestRunFactsPreferTheFirstCallerAndDifficulty(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	for i, r := range []struct {
		harness, model, caller, difficulty string
	}{{"pi", "m_old", "s_caller", "hard"}, {"pi", "m_new", "", ""}} {
		if _, err := db.Exec(`INSERT INTO worker_runs(node_id,session_id,harness,model,outcome,ended_at,caller,difficulty)
			VALUES('n_1','s_w',?,?,'complete',?,?,?)`, r.harness, r.model, i, r.caller, r.difficulty); err != nil {
			t.Fatal(err)
		}
	}
	latest, err := LatestRunFacts(db, "s_w")
	if err != nil || latest.Model != "m_new" || latest.Harness != "pi" {
		t.Fatalf("latest = %+v, %v", latest, err)
	}
	if caller, err := FirstRunCaller(db, "s_w"); err != nil || caller != "s_caller" {
		t.Fatalf("caller = %q, %v", caller, err)
	}
	if difficulty, err := FirstRunDifficulty(db, "s_w"); err != nil || difficulty != "hard" {
		t.Fatalf("difficulty = %q, %v", difficulty, err)
	}
}

// The worker log's run row carries the session's project and owner JSON, the
// node name and the stored usage.
func TestWorkerLogRowsReadAStoredRun(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	if _, err := db.Exec(`INSERT INTO nodes(id,hostname,os,token_hash,created_at) VALUES('n_1','host one','darwin','h',0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO sessions(id,node_id,harness,native_id,last_seen,worker)
		VALUES('s_w','n_1','pi','n_w',0,'{"project":"p","owner":"s_owner"}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO worker_runs(node_id,session_id,harness,model,outcome,ended_at,started_at,usage_in,usage_out)
		VALUES('n_1','s_w','pi','m','complete',20,10,12,3)`); err != nil {
		t.Fatal(err)
	}
	rows, err := WorkerLogRows(db, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	r := rows[0]
	if r.SessionID != "s_w" || r.Hostname != "host one" || r.Project != "p" || r.CallerSessionID != "s_owner" ||
		r.Outcome != "complete" || r.StartedAt != 10 || r.EndedAt != 20 || r.Tokens.In != 12 || r.Tokens.Out != 3 || r.Cost.Valid {
		t.Fatalf("row = %+v", r)
	}
	caller, err := WorkerCaller(db, "s_w")
	if err != nil || caller.Harness != "pi" || caller.Name != "s_w" || caller.Hostname != "host one" {
		t.Fatalf("caller = %+v, %v", caller, err)
	}
}

// Only a brief defect counts for the briefing caller.
func TestBriefDefectsByCallersCountsOnlyBriefBlame(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	for _, r := range []struct {
		caller, blame string
	}{{"s_a", "brief"}, {"s_a", "brief"}, {"s_b", "worker"}} {
		if _, err := db.Exec(`INSERT INTO worker_defects(session_id,caller,at,blame) VALUES('s_w',?,0,?)`, r.caller, r.blame); err != nil {
			t.Fatal(err)
		}
	}
	counts, err := BriefDefectsByCallers(db, []string{"s_a", "s_b"})
	if err != nil || counts["s_a"] != 2 || counts["s_b"] != 0 {
		t.Fatalf("counts = %+v, %v", counts, err)
	}
	if counts, err := BriefDefectsByCallers(db, nil); err != nil || len(counts) != 0 {
		t.Fatalf("no callers = %+v, %v, want an empty map", counts, err)
	}
}

// A start is claimed once, keeps its done list, and binds the session its
// launch answered with.
func TestAStartIsClaimedOnceAndKeepsItsSession(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	if err := InsertWorkerStart(db, WorkerStartInsert{Ref: "r_1", NodeID: "n_1", Owner: "s_owner",
		Project: "p", Harness: "pi", CreatedAt: 1, Done: `["one"]`}); err != nil {
		t.Fatal(err)
	}
	rec, err := StartRecord(db, "r_1", "n_1")
	if err != nil || rec.State != "open" || rec.Project != "p" || rec.Permissions != "" {
		t.Fatalf("record = %+v, %v", rec, err)
	}
	if claimed, err := ClaimStart(db, "r_1", "n_1"); err != nil || !claimed {
		t.Fatalf("claim = %v, %v, want claimed", claimed, err)
	}
	if claimed, err := ClaimStart(db, "r_1", "n_1"); err != nil || claimed {
		t.Fatalf("second claim = %v, %v, want refused", claimed, err)
	}
	if err := UnclaimStart(db, "r_1", "n_1"); err != nil {
		t.Fatal(err)
	}
	if err := CloseStart(db, "r_1", "n_1", "s_w", 5); err != nil {
		t.Fatal(err)
	}
	state, err := StartState(db, "r_1")
	if err != nil || state.State != "closed" || state.SessionID != "s_w" || state.Owner != "s_owner" {
		t.Fatalf("state = %+v, %v", state, err)
	}
	// A later answer never replaces the session a start already bound.
	if err := CloseStart(db, "r_1", "n_1", "s_other", 6); err != nil {
		t.Fatal(err)
	}
	if state, err := StartState(db, "r_1"); err != nil || state.SessionID != "s_w" {
		t.Fatalf("session after second close = %+v, %v", state, err)
	}
	if done, err := StartDone(db, "s_w"); err != nil || done != `["one"]` {
		t.Fatalf("done = %q, %v", done, err)
	}
	if node, err := StartNodeOwner(db, "r_1"); err != nil || node.NodeID != "n_1" || node.Owner != "s_owner" {
		t.Fatalf("node and owner = %+v, %v", node, err)
	}
}

// A not-started start is ended once; a closed start is left alone; only open and
// starting starts are counted.
func TestNotStartedEndsOnlyAnOpenStart(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	for _, ref := range []string{"r_open", "r_starting", "r_closed"} {
		if err := InsertWorkerStart(db, WorkerStartInsert{Ref: ref, NodeID: "n_1", Owner: "s_owner", CreatedAt: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ClaimStart(db, "r_starting", "n_1"); err != nil {
		t.Fatal(err)
	}
	if err := CloseStart(db, "r_closed", "n_1", "s_w", 2); err != nil {
		t.Fatal(err)
	}
	if n, err := OpenStartCount(db); err != nil || n != 2 {
		t.Fatalf("open count = %d, %v, want 2", n, err)
	}
	if err := DeclareStartNotStarted(db, "r_starting", 5, "why"); err != nil {
		t.Fatal(err)
	}
	if err := DeclareStartNotStarted(db, "r_closed", 5, "why"); err != nil {
		t.Fatal(err)
	}
	if state, err := StartState(db, "r_starting"); err != nil || state.State != "not_started" {
		t.Fatalf("starting start = %+v, %v, want not started", state, err)
	}
	if state, err := StartState(db, "r_closed"); err != nil || state.State != "closed" {
		t.Fatalf("closed start = %+v, %v, want still closed", state, err)
	}
}

// Unknown launches are listed only once they are past the timeout.
func TestUnknownStartsListsOnlyStaleLaunches(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	for _, r := range []struct {
		ref       string
		createdAt int64
	}{
		{"r_old", 1},
		{"r_new", 100},
	} {
		if err := InsertWorkerStart(db, WorkerStartInsert{Ref: r.ref, NodeID: "n_1", Owner: "s_owner", CreatedAt: r.createdAt}); err != nil {
			t.Fatal(err)
		}
		if err := MarkStartUnknown(db, r.ref, "n_1"); err != nil {
			t.Fatal(err)
		}
	}
	stale, err := UnknownStarts(db, 50)
	if err != nil || len(stale) != 1 || stale[0].Ref != "r_old" {
		t.Fatalf("stale = %+v, %v", stale, err)
	}
}

// The worker task marker names the worker's node and owner, and the start that
// bound the receiving session.
func TestRecipientWorkerNodeAndBoundStart(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	if _, err := db.Exec(`INSERT INTO sessions(id,node_id,harness,native_id,last_seen,worker)
		VALUES('s_w','n_1','pi','n_w',0,'{"owner":"s_owner"}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO sessions(id,node_id,harness,native_id,last_seen)
		VALUES('s_bystander','n_1','pi','n_b',0)`); err != nil {
		t.Fatal(err)
	}
	rec, err := RecipientWorkerNode(db, "s_w")
	if err != nil || rec.NodeID != "n_1" || rec.Owner != "s_owner" {
		t.Fatalf("recipient = %+v, %v", rec, err)
	}
	if _, err := RecipientWorkerNode(db, "s_bystander"); err == nil {
		t.Fatal("a session that is no worker must have no recipient row")
	}
	if err := InsertWorkerStart(db, WorkerStartInsert{Ref: "r_1", NodeID: "n_1", Owner: "s_owner", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := BindStartSession(db, "s_w", "r_1", "n_1"); err != nil {
		t.Fatal(err)
	}
	if err := BindStartSession(db, "s_other", "r_1", "n_1"); err != nil {
		t.Fatal(err)
	}
	if n, err := CountStartBound(db, "r_1", "n_1", "s_owner", "s_w"); err != nil || n != 1 {
		t.Fatalf("bound = %d, %v, want 1", n, err)
	}
	if n, err := CountStartBound(db, "r_1", "n_1", "s_owner", "s_other"); err != nil || n != 0 {
		t.Fatalf("bound to the second answer = %d, %v, want 0", n, err)
	}
}

// Pruning keeps open starts and recent closed ones.
func TestPruningKeepsOpenAndRecentStarts(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	if err := InsertWorkerStart(db, WorkerStartInsert{Ref: "r_open", NodeID: "n_1", Owner: "s_owner", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := InsertWorkerStart(db, WorkerStartInsert{Ref: "r_old", NodeID: "n_1", Owner: "s_owner", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := AbandonStart(db, "r_old", "n_1", 1); err != nil {
		t.Fatal(err)
	}
	if err := InsertWorkerStart(db, WorkerStartInsert{Ref: "r_new", NodeID: "n_1", Owner: "s_owner", CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if err := AbandonStart(db, "r_new", "n_1", 100); err != nil {
		t.Fatal(err)
	}
	if err := PruneClosedStarts(db, 50); err != nil {
		t.Fatal(err)
	}
	for ref, want := range map[string]bool{"r_open": true, "r_old": false, "r_new": true} {
		_, err := StartState(db, ref)
		if got := err == nil; got != want {
			t.Fatalf("start %s present = %v, want %v (err %v)", ref, got, want, err)
		}
	}
}

// One lookups read matches each entry to its own assessment and notice. A
// running entry has no notice yet.
func TestWorkerRunLookupsMatchEachEntry(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	for _, s := range []struct{ id, worker string }{{"s_1", ""}, {"s_2", "{}"}} {
		if _, err := db.Exec(`INSERT INTO sessions(id,node_id,harness,native_id,last_seen,worker)
			VALUES(?,'n_1','pi',?,0,?)`, s.id, s.id+"_native", s.worker); err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range []struct {
		run       string
		session   string
		startedAt int64
	}{
		{"run_1", "s_1", 1000 * int64(time.Second)},
		{"run_2", "s_1", 3000 * int64(time.Second)},
	} {
		if _, err := db.Exec(`INSERT INTO worker_assessments(run_id,session_id,started_at,assessed_at,reasoning,scope,coupling,
			uncertainty,verification,risk,d,label,bottleneck,confidence,rules_version,judge_harness,judge_model,reasons,picker_label,error)
			VALUES(?,?,?,0,0,0,0,0,0,0,3,?,'','','','pi','m','{}','','')`, a.run, a.session, a.startedAt, a.run+" label"); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []struct {
		id        string
		session   string
		createdAt int64
		body      string
	}{
		{"m_1", "s_1", 1000 * int64(time.Second), "[agent-net worker notice]\nworker: pi\nnote: first"},
		{"m_2", "s_1", 3000 * int64(time.Second), "[agent-net worker notice]\nworker: pi\nnote: second"},
	} {
		if _, err := db.Exec(`INSERT INTO messages(id,conversation_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
			VALUES(?,'c_1',?,'s_owner','notification',?,0,?,?,0,'stored')`, m.id, m.session, m.body, m.id, m.createdAt); err != nil {
			t.Fatal(err)
		}
	}
	lookups, err := WorkerRunLookups(db, []RunLookup{
		{Session: "s_1", StartedAt: 1000, EndedAt: 1100},
		{Session: "s_2", StartedAt: 2000, Running: true},
		{Session: "s_1", StartedAt: 3000, EndedAt: 3100},
	})
	if err != nil || len(lookups) != 3 {
		t.Fatalf("lookups = %+v, %v", lookups, err)
	}
	if !lookups[0].Assessment.Valid || !strings.Contains(lookups[0].Assessment.String, "run_1 label") ||
		!lookups[0].Notice.Valid || !strings.Contains(lookups[0].Notice.String, "first") {
		t.Fatalf("first lookup = %+v", lookups[0])
	}
	if lookups[1].Assessment.Valid || lookups[1].Notice.Valid {
		t.Fatalf("running lookup = %+v, want nothing", lookups[1])
	}
	if !lookups[2].Assessment.Valid || !strings.Contains(lookups[2].Assessment.String, "run_2 label") ||
		!lookups[2].Notice.Valid || !strings.Contains(lookups[2].Notice.String, "second") {
		t.Fatalf("third lookup = %+v", lookups[2])
	}
}

func TestModelRecordsKeepTheNewestAuthFailureAndSuccessPerModel(t *testing.T) {
	t.Parallel()
	q, ctx := New(openTestDB(t)), context.Background()
	for _, err := range []error{
		q.RecordModelFailure(ctx, RecordModelFailureParams{NodeID: "n", Harness: "h", Model: "m", At: 10, AuthAt: 10}),
		q.RecordModelFailure(ctx, RecordModelFailureParams{NodeID: "n", Harness: "h", Model: "m", At: 20}),
		q.RecordModelAuthFailure(ctx, RecordModelAuthFailureParams{NodeID: "n", Harness: "h", Model: "m", AuthAt: 5}),
		q.RecordModelSuccess(ctx, RecordModelSuccessParams{NodeID: "n", Harness: "h", Model: "m", SuccessAt: 30}),
		q.RecordModelAuthFailure(ctx, RecordModelAuthFailureParams{NodeID: "n", Harness: "h", Model: "signin", AuthAt: 40}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	failed, err := q.FailedModelTimes(ctx, FailedModelTimesParams{NodeID: "n", Harness: "h", At: 1})
	if err != nil || len(failed) != 1 || failed[0].Model != "m" || failed[0].At != 20 {
		t.Fatalf("failed = %+v, %v", failed, err)
	}
	succeeded, err := q.SucceededModelTimes(ctx, SucceededModelTimesParams{NodeID: "n", Harness: "h", SuccessAt: 1})
	if err != nil || len(succeeded) != 1 || succeeded[0].SuccessAt != 30 {
		t.Fatalf("succeeded = %+v, %v", succeeded, err)
	}
	auth, err := q.ModelAuthRows(ctx, ModelAuthRowsParams{NodeID: "n", Harness: "h"})
	slices.SortFunc(auth, func(a, b ModelAuthRowsRow) int { return strings.Compare(a.Model, b.Model) })
	if want := []ModelAuthRowsRow{{Model: "m", AuthAt: 10, SuccessAt: 30}, {Model: "signin", AuthAt: 40}}; err != nil || !slices.Equal(auth, want) {
		t.Fatalf("auth = %+v, %v; want %+v", auth, err, want)
	}
}

func TestQuotaBlockIsReplacedAndEndsAtItsReset(t *testing.T) {
	t.Parallel()
	q, ctx := New(openTestDB(t)), context.Background()
	for _, label := range []string{"old", "weekly"} {
		if err := q.RecordQuotaBlock(ctx, RecordQuotaBlockParams{NodeID: "n", Provider: "p", WindowID: "w", WindowLabel: label, ResetsAt: 100, At: 1}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := q.NodeQuotaBlocks(ctx, NodeQuotaBlocksParams{NodeID: "n", ResetsAt: 99})
	if err != nil || len(got) != 1 || got[0].WindowLabel != "weekly" || got[0].ResetsAt != 100 {
		t.Fatalf("blocks = %+v, %v", got, err)
	}
	if got, err = q.NodeQuotaBlocks(ctx, NodeQuotaBlocksParams{NodeID: "n", ResetsAt: 100}); err != nil || len(got) != 0 {
		t.Fatalf("after the reset = %+v, %v", got, err)
	}
}

func TestOldRunsArePrunedAndTheRestAreHandedBackToTheirCaller(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	q, ctx := New(db), context.Background()
	if _, err := db.Exec(`INSERT INTO worker_runs(node_id,session_id,harness,outcome,ended_at,caller_session_id) VALUES
		('n','old','h','done',1,'c'),('n','late','h','done',30,'c'),('n','early','h','done',20,'c'),('n','other','h','done',20,'x')`); err != nil {
		t.Fatal(err)
	}
	n, err := q.DeleteRunsEndedBefore(ctx, 10)
	if err != nil || n != 1 {
		t.Fatalf("pruned %d, %v", n, err)
	}
	got, err := q.CallerHandbackSessions(ctx, CallerHandbackSessionsParams{EndedAt: 0, CallerSessionID: "c"})
	if err != nil || !slices.Equal(got, []string{"early", "late"}) {
		t.Fatalf("hand-backs = %v, %v", got, err)
	}
}

func TestBindOwnerStartSessionBindsOnlyTheOwnersUnboundStart(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	q, ctx := New(db), context.Background()
	if _, err := db.Exec(`INSERT INTO worker_starts(ref,node_id,owner,created_at) VALUES('r','n','o',0)`); err != nil {
		t.Fatal(err)
	}
	for _, p := range []BindOwnerStartSessionParams{
		{SessionID: "wrong", Ref: "r", NodeID: "n", Owner: "someone"},
		{SessionID: "first", Ref: "r", NodeID: "n", Owner: "o"},
		{SessionID: "second", Ref: "r", NodeID: "n", Owner: "o"},
	} {
		if err := q.BindOwnerStartSession(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	var session string
	if err := db.QueryRow(`SELECT session_id FROM worker_starts WHERE ref='r'`).Scan(&session); err != nil || session != "first" {
		t.Fatalf("session = %q, %v", session, err)
	}
}
