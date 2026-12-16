package gateway

import (
	"context"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// testTaskAfterFailedRevision builds a change with a passing test on revision
// 1, a failing test on revision 2, and a ready test task on revision 3, and
// returns the body the merger receives.
func testTaskAfterFailedRevision(t *testing.T) (*deliveryRig, string) {
	t.Helper()
	r := setupMergerRig(t)
	// The test slot fact names each session from the gateway record, so the
	// sessions carry the names the slot report uses for them.
	for id, name := range map[string]string{r.worker: "scout", r.deepseek: "relay"} {
		if _, err := r.s.RenameSession(id, name); err != nil {
			t.Fatal(err)
		}
	}
	r.g.store.machineFacts = r.g.stepMachineFacts
	r.g.usage.set(r.a, r.s.now(), protocol.UsageReport{
		Machine: protocol.MachineUsage{Cores: 16, CPUAvg: 42, Load: [3]float64{1.2, 2.5, 3.1}},
		TestSlot: &protocol.TestSlotUsage{Held: true, HeldBy: r.worker, HeldByName: "scout", Parallel: 12,
			Queued: []protocol.TestSlotWaiter{{SessionID: r.deepseek, Name: "relay"}}},
	})

	q := r.workerSubmit("feature/history", commitA)
	q.DiffStat = "a | 4 +-\n1 file changed, 2 insertions(+), 2 deletions(-)"
	id := r.submit(r.a, q).Change.Change.ID
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: id, StepRef: stepAccept, Result: protocol.StepResultPass, Commit: commitA})
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.sonnet, ChangeID: id, StepRef: protocol.StepRef{Step: protocol.StepTest}, Result: protocol.StepResultPass, Commit: commitA,
		Fields: map[string]string{protocol.FieldSuite: protocol.SuiteChanged, protocol.FieldTestedCommit: commitA}})

	q = r.workerSubmit("feature/history", commitB)
	q.DiffStat = "a | 6 +-\n1 file changed, 2 insertions(+), 2 deletions(-)"
	r.submit(r.a, q)
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: id, StepRef: stepAccept, Result: protocol.StepResultPass, Commit: commitB})
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.sonnet, ChangeID: id, StepRef: protocol.StepRef{Step: protocol.StepTest}, Result: protocol.StepResultFail, Commit: commitB,
		Fields: map[string]string{protocol.FieldSuite: protocol.SuiteChanged, protocol.FieldFailingTest: "suite_alpha"}})

	addTestRun(t, r, id, 1, "run-check", commitA, 0, 1200)
	addTestRun(t, r, id, 1, "run-more", commitA, 0, 500)
	addTestRun(t, r, id, 2, "run-pass-on-fail-rev", commitB, 0, 100)
	addTestRun(t, r, id, 2, "run-fail", commitB, 2, 900)

	// The same command failed on the change's base, so the task says the
	// failure is not new. Another command on the base is not named.
	base := r.submit(r.a, r.workerSubmit("feature/base", commitBase)).Change.Change.ID
	addTestRun(t, r, base, 1, "run-fail", commitBase, 2, 900)
	addTestRun(t, r, base, 1, "other-command", commitBase, 2, 900)

	q = r.workerSubmit("feature/history", commitC)
	q.DiffStat = "a | 8 +-\n1 file changed, 2 insertions(+), 2 deletions(-)"
	r.submit(r.a, q)
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: id, StepRef: stepAccept, Result: protocol.StepResultPass, Commit: commitC})

	r.g.dispatchStepTasks(context.Background())
	return r, latestMessageBody(t, r, r.sonnet)
}

func addTestRun(t *testing.T, r *deliveryRig, change string, revision int, command, head string, exit int, ms int64) {
	t.Helper()
	if _, err := r.s.db.Exec(`INSERT INTO delivery_test_runs(id,change_id,revision,session,command,cwd,head_commit,exit_code,duration_ms,started_at,at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`, protocol.NewID("tr"), change, revision, r.sonnet,
		command, "/code/demo", head, exit, ms, r.s.now().Unix(), r.s.now().Unix()); err != nil {
		t.Fatal(err)
	}
}

func latestMessageBody(t *testing.T, r *deliveryRig, session string) string {
	t.Helper()
	var body string
	if err := r.s.db.QueryRow(`SELECT body FROM messages WHERE recipient=? ORDER BY rowid DESC LIMIT 1`, session).Scan(&body); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestTestTaskNamesLastPassAndFailure(t *testing.T) {
	t.Parallel()
	r, body := testTaskAfterFailedRevision(t)

	for _, want := range []string{
		"last passing test: " + commitA + " (revision 1, suite changed)",
		"last passing runs:",
		"run: run-check, head " + commitA + ", exit 0, 1.2s",
		"run: run-more, head " + commitA + ", exit 0, 500ms",
		"failed last revision: suite_alpha",
		"failed last revision runs:",
		"run: run-fail, exit 2, 900ms",
		"failed on the default branch at " + commitBase + ": run-fail",
		"machine: 16 cores, 5-min load 2.50",
		"test slot: held by scout (" + r.worker + "), budget 12 cores; queued: relay (" + r.deepseek + ")",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("test task lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "other-command") {
		t.Errorf("a command that did not fail on the previous revision reached the default branch line:\n%s", body)
	}
}

// A run that passed on the previous revision is not listed among its failures.
func TestFailedRunsListOnlyFailures(t *testing.T) {
	t.Parallel()
	_, body := testTaskAfterFailedRevision(t)
	if strings.Contains(body, "run-pass-on-fail-rev") {
		t.Errorf("a passing run is listed as a failure:\n%s", body)
	}
}

func TestRunLinesCountTheRunsOverTheCap(t *testing.T) {
	t.Parallel()
	runs := make([]protocol.TestRun, 22)
	for i := range runs {
		runs[i] = protocol.TestRun{Command: "run", ExitCode: 0, DurationMS: 1}
	}
	lines := runLines(runs, false)
	if len(lines) != maxRunsShown+1 || lines[len(lines)-1] != "(2 earlier runs)" {
		t.Fatalf("lines = %d, last = %q", len(lines), lines[len(lines)-1])
	}
}

func TestTestSlotFactNamesTheSession(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	g := &Gateway{store: s}
	held := &protocol.TestSlotUsage{Held: true, HeldBy: "s_other", HeldByName: "scout", Parallel: 8}
	cases := []struct {
		name string
		slot *protocol.TestSlotUsage
		want string
	}{
		{"free", &protocol.TestSlotUsage{Parallel: 6}, "test slot: free, budget 6 cores"},
		{"another session", held, "test slot: held by scout (s_other), budget 8 cores"},
	}
	for _, c := range cases {
		if got := g.testSlotFact(c.slot); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	queued := &protocol.TestSlotUsage{Held: true, HeldBy: "s_other", HeldByName: "scout", Parallel: 8,
		Queued: []protocol.TestSlotWaiter{{SessionID: "s_merger", Name: "merger"}, {SessionID: "s_relay", Name: "relay"}}}
	if got := g.testSlotFact(queued); got != "test slot: held by scout (s_other), budget 8 cores; queued: merger (s_merger), relay (s_relay)" {
		t.Errorf("queue: %q", got)
	}
}

// The gateway owns session names, and a rename leaves the harness title the
// daemon reports behind. The fact must name the session by its current name.
func TestTestSlotFactNamesTheSessionByItsCurrentName(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	node, _, _ := s.CreateNode("box", "linux")
	id := shopSession(t, s, node, "n1")
	if _, err := s.RenameSession(id, "agent-net lead"); err != nil {
		t.Fatal(err)
	}
	g := &Gateway{store: s}
	slot := &protocol.TestSlotUsage{Held: true, HeldBy: id, HeldByName: "harness", Parallel: 8}
	if got, want := g.testSlotFact(slot), "test slot: held by agent-net lead ("+id+"), budget 8 cores"; got != want {
		t.Fatalf("held: %q, want %q", got, want)
	}
	slot.Queued = []protocol.TestSlotWaiter{{SessionID: id, Name: "harness"}}
	if got := g.testSlotFact(slot); !strings.Contains(got, "agent-net lead ("+id+")") {
		t.Fatalf("queued: %q", got)
	}
	t.Logf("test slot fact: %s", g.testSlotFact(&protocol.TestSlotUsage{Held: true, HeldBy: id, HeldByName: "harness", Parallel: 8}))
}

func TestFirstTestTaskHasNoHistoryLines(t *testing.T) {
	t.Parallel()
	r := setupMergerRig(t)
	q := r.workerSubmit("feature/first", commitA)
	q.DiffStat = "a | 4 +-\n1 file changed, 2 insertions(+), 2 deletions(-)"
	id := r.submit(r.a, q).Change.Change.ID
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: id, StepRef: stepAccept, Result: protocol.StepResultPass, Commit: commitA})

	r.g.dispatchStepTasks(context.Background())
	body := latestMessageBody(t, r, r.sonnet)
	for _, unwanted := range []string{"last passing test:", "last passing runs:", "failed last revision:", "failed last revision runs:"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("first test task has %q:\n%s", unwanted, body)
		}
	}
}

// A run is kept only for a session of the sending machine that claims a test
// step, and the task shows it on that revision.
func TestRecordTestRunTiesToTheClaimedTestStep(t *testing.T) {
	t.Parallel()
	r := setupMergerRig(t)
	q := r.workerSubmit("feature/run", commitA)
	id := r.submit(r.a, q).Change.Change.ID
	r.mustReport(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: id, StepRef: stepAccept, Result: protocol.StepResultPass, Commit: commitA})
	if _, err := r.s.ClaimStep(r.a, protocol.StepClaimRequest{SessionID: r.sonnet, ChangeID: id, StepRef: protocol.StepRef{Step: protocol.StepTest}, Commit: commitA}); err != nil {
		t.Fatal(err)
	}
	rec := protocol.TestRun{SessionID: r.sonnet, Command: "run-check", Cwd: "/code/demo", HeadCommit: commitA, ExitCode: 0, DurationMS: 1200, StartedAt: r.s.now().Unix()}
	res, err := r.s.RecordTestRun(r.a, rec)
	if err != nil || !res.Recorded {
		t.Fatalf("valid run: %+v %v", res, err)
	}
	var command, head string
	var revision, exit int
	if err := r.s.db.QueryRow(`SELECT command,head_commit,revision,exit_code FROM delivery_test_runs WHERE change_id=?`, id).Scan(&command, &head, &revision, &exit); err != nil {
		t.Fatal(err)
	}
	if command != "run-check" || head != commitA || revision != 1 || exit != 0 {
		t.Fatalf("run = %q, %s, revision %d, exit %d", command, head, revision, exit)
	}

	// A suite killed by a signal reports -1; it is a failure, not a pass.
	rec = protocol.TestRun{SessionID: r.sonnet, Command: "run-killed", HeadCommit: commitA, ExitCode: -1, DurationMS: 50, StartedAt: r.s.now().Unix()}
	if res, err = r.s.RecordTestRun(r.a, rec); err != nil || !res.Recorded {
		t.Fatalf("killed run: %+v %v", res, err)
	}
	if err := r.s.db.QueryRow(`SELECT exit_code FROM delivery_test_runs WHERE command='run-killed'`).Scan(&exit); err != nil || exit != 1 {
		t.Fatalf("killed run exit = %d, want 1: %v", exit, err)
	}

	// A session of another machine, and a session with no claim, record nothing
	// and say why.
	res, err = r.s.RecordTestRun(r.a, protocol.TestRun{SessionID: r.deepseek, Command: "other-machine", HeadCommit: commitA, StartedAt: r.s.now().Unix()})
	if err != nil || res.Recorded || !strings.Contains(res.Note, "not on this machine") {
		t.Fatalf("other machine: %+v %v", res, err)
	}
	res, err = r.s.RecordTestRun(r.a, protocol.TestRun{SessionID: r.caller, Command: "no-claim", HeadCommit: commitA, StartedAt: r.s.now().Unix()})
	if err != nil || res.Recorded || res.Note != protocol.TestRunNotClaimed {
		t.Fatalf("no claim: %+v %v", res, err)
	}
	var count int
	if err := r.s.db.QueryRow(`SELECT COUNT(*) FROM delivery_test_runs`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("runs = %d, want 2: %v", count, err)
	}
}
