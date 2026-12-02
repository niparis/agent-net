package gateway

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestTrackRecordCountsAndMedian(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	now := s.now()
	add := func(node, harness, model, outcome string, ago time.Duration, run time.Duration) {
		t.Helper()
		if err := s.RecordWorkerRun(protocol.WorkerRun{NodeID: node, SessionID: "s_" + outcome + harness,
			Harness: harness, Model: model, Outcome: outcome,
			StartedAt: now.Add(-ago).Add(-run).Unix(), EndedAt: now.Add(-ago).Unix(), RunSeconds: int64(run / time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	add("n1", "pi", "terra", protocol.OutcomeComplete, time.Hour, 180*time.Second)
	add("n1", "pi", "terra", protocol.OutcomePartial, 2*time.Hour, 60*time.Second)
	add("n1", "pi", "terra", protocol.OutcomePartial, 3*time.Hour, 60*time.Second)
	add("n1", "pi", "terra", protocol.OutcomePartial, 4*time.Hour, 60*time.Second)
	add("n1", "opencode", "other", protocol.OutcomeFailed, time.Hour, 30*time.Second)
	add("n2", "pi", "terra", protocol.OutcomeTimedOut, time.Hour, 10*time.Second)

	tr, ok, err := s.TrackRecord("n1", "pi", "terra", 30*24*time.Hour)
	if err != nil || !ok {
		t.Fatalf("track record: %v %v", ok, err)
	}
	if tr.Runs != 4 || tr.Complete != 1 || tr.Partial != 3 || tr.Failed != 0 || tr.TimedOut != 0 {
		t.Errorf("counts: %+v", tr)
	}
	if tr.MedianRunSeconds != 60 {
		t.Errorf("median: %d", tr.MedianRunSeconds)
	}
	if tr.Resumable {
		t.Error("Pi cannot resume")
	}
	all, err := s.TrackRecords("n1", 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all[0].Harness != "opencode" || all[1].Model != "terra" {
		t.Errorf("tracks: %+v", all)
	}
	other, ok, _ := s.TrackRecord("n2", "pi", "terra", 30*24*time.Hour)
	if !ok || other.TimedOut != 1 || other.Runs != 1 {
		t.Errorf("other node: %+v", other)
	}
}

// A stopped run is counted apart and never as a failure (a stop on request is
// not the model's fault).
func TestTrackRecordCountsStoppedApart(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	now := s.now()
	add := func(outcome string, ago time.Duration) {
		t.Helper()
		if err := s.RecordWorkerRun(protocol.WorkerRun{NodeID: "n1", SessionID: "s_" + outcome,
			Harness: "opencode", Model: "m1", Outcome: outcome,
			StartedAt: now.Add(-ago).Unix(), EndedAt: now.Add(-ago).Unix(), RunSeconds: 30}); err != nil {
			t.Fatal(err)
		}
	}
	add(protocol.OutcomeStopped, time.Hour)
	add(protocol.OutcomeComplete, 2*time.Hour)
	add(protocol.OutcomeFailed, 3*time.Hour)
	tr, ok, err := s.TrackRecord("n1", "opencode", "m1", 30*24*time.Hour)
	if err != nil || !ok {
		t.Fatalf("track record: %v %v", ok, err)
	}
	if tr.Runs != 3 || tr.Stopped != 1 || tr.Failed != 1 || tr.Complete != 1 {
		t.Errorf("counts: %+v", tr)
	}
	if !strings.Contains(tr.Line(), "1 stopped") {
		t.Errorf("line: %q", tr.Line())
	}
	subject, ok, err := s.TrackSubject(protocol.SubjectModel, "m1", 30*24*time.Hour)
	if err != nil || !ok || subject.Stopped != 1 || subject.Failed != 1 {
		t.Errorf("model subject: %+v %v %v", subject, ok, err)
	}
}

func TestTrackRecordKeepsThirtyDays(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	now := s.now()
	old := protocol.WorkerRun{NodeID: "n1", SessionID: "s_old", Harness: "pi", Model: "terra",
		Outcome: protocol.OutcomeComplete, StartedAt: now.Add(-31 * 24 * time.Hour).Unix(), EndedAt: now.Add(-31 * 24 * time.Hour).Unix()}
	if err := s.RecordWorkerRun(old); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.TrackRecord("n1", "pi", "terra", 30*24*time.Hour); ok {
		t.Error("a run older than 30 days was counted")
	}
	res, err := s.Prune(Retention{WorkerRuns: 30 * 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if res.WorkerRuns != 1 {
		t.Errorf("pruned %d runs, want 1", res.WorkerRuns)
	}
}

func TestPlaybookNotes(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	if err := s.SetPlaybook("deepseek-v4.1-flash", "", "Ask for a checklist."); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPlaybook("deepseek-v4.1-flash", "opencode", "Commit on the branch."); err != nil {
		t.Fatal(err)
	}
	n, ok, err := s.PlaybookFor("deepseek-v4.1-flash", "opencode")
	if err != nil || !ok || n.Note != "Commit on the branch." || n.Harness != "opencode" {
		t.Fatalf("exact harness: %+v %v %v", n, ok, err)
	}
	n, ok, _ = s.PlaybookFor("deepseek-v4.1-flash", "pi")
	if !ok || n.Note != "Ask for a checklist." || n.Harness != "" {
		t.Errorf("fallback to the model-wide note: %+v %v", n, ok)
	}
	if _, ok, _ := s.PlaybookFor("unknown", ""); ok {
		t.Error("an unknown model has a note")
	}
	// An empty note removes the entry. Removing the model-wide note leaves the
	// harness note; removing that leaves nothing.
	if err := s.SetPlaybook("deepseek-v4.1-flash", "", ""); err != nil {
		t.Fatal(err)
	}
	if n, ok, _ := s.PlaybookFor("deepseek-v4.1-flash", "opencode"); !ok || n.Note != "Commit on the branch." {
		t.Errorf("removing the model-wide note changed the harness note: %+v %v", n, ok)
	}
	if _, ok, _ := s.PlaybookFor("deepseek-v4.1-flash", "pi"); ok {
		t.Error("the model-wide note was not removed")
	}
	if err := s.SetPlaybook("deepseek-v4.1-flash", "opencode", ""); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.PlaybookFor("deepseek-v4.1-flash", "opencode"); ok {
		t.Error("the harness note was not removed")
	}
	if err := s.SetPlaybook("m", "", strings.Repeat("x", protocol.PlaybookNoteMaxBytes+1)); err == nil {
		t.Error("an oversized note was accepted")
	}
}

func TestRecentWorkerFailuresExcludeStopsAndOldRuns(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	now := s.now()
	for _, r := range []protocol.WorkerRun{
		{NodeID: "n1", Harness: "pi", Model: "failed", Outcome: protocol.OutcomeFailed, EndedAt: now.Unix()},
		{NodeID: "n1", Harness: "pi", Model: "stopped", Outcome: protocol.OutcomeStopped, EndedAt: now.Unix()},
		{NodeID: "n1", Harness: "pi", Model: "old", Outcome: protocol.OutcomeFailed, EndedAt: now.Add(-48 * time.Hour).Unix()},
	} {
		if err := s.RecordWorkerRun(r); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.RecentWorkerFailures("n1", "pi")
	if err != nil || !got["failed"] || got["stopped"] || got["old"] {
		t.Fatalf("got %v, %v", got, err)
	}
}

// The track record sums the two rework counters per harness and model.
func TestTrackRecordSumsReworkPerModel(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	now := s.now()
	add := func(harness, model, outcome string, cont, fix int) {
		t.Helper()
		if err := s.RecordWorkerRun(protocol.WorkerRun{NodeID: "n1", SessionID: "s_" + outcome + harness + model,
			Harness: harness, Model: model, Outcome: outcome, Continue: cont, Fix: fix,
			StartedAt: now.Add(-time.Hour).Unix(), EndedAt: now.Unix()}); err != nil {
			t.Fatal(err)
		}
	}
	add("opencode", "m1", protocol.OutcomePartial, 2, 0)
	add("opencode", "m1", protocol.OutcomeComplete, 3, 1)
	add("codex", "m2", protocol.OutcomeComplete, 0, 2)

	tr, ok, err := s.TrackRecord("n1", "opencode", "m1", 30*24*time.Hour)
	if err != nil || !ok {
		t.Fatalf("track record: %v %v", ok, err)
	}
	if tr.Continue != 5 || tr.Fix != 1 {
		t.Errorf("rework counters: %+v", tr)
	}
	if line := tr.Line(); !strings.Contains(line, "5 continue") || !strings.Contains(line, "1 fix") {
		t.Errorf("line: %q", line)
	}
	if got := tr.ReworkLine(); got != "complete 1 · continue 5 · fix 1" {
		t.Errorf("rework line: %q", got)
	}
	other, ok, err := s.TrackRecord("n1", "codex", "m2", 30*24*time.Hour)
	if err != nil || !ok || other.Continue != 0 || other.Fix != 2 {
		t.Errorf("other model: %+v %v %v", other, ok, err)
	}
}

func TestWorkerRunStoresTouches(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	err := s.RecordWorkerRun(protocol.WorkerRun{NodeID: "node", Harness: "codex", Outcome: protocol.OutcomeComplete, Touches: []string{"db", "tests"}, DifficultyUsed: "hard"})
	if err != nil {
		t.Fatal(err)
	}
	var touches, used string
	if err := s.db.QueryRow(`SELECT touches, difficulty_used FROM worker_runs`).Scan(&touches, &used); err != nil {
		t.Fatal(err)
	}
	if touches != "db,tests" || used != "hard" {
		t.Fatalf("got %q %q", touches, used)
	}
}

func TestTrackInfraIsNeutral(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	for _, run := range []protocol.WorkerRun{
		{NodeID: "n", SessionID: "infra", Harness: "pi", Model: "m", Outcome: protocol.OutcomeInfra, EndedAt: s.now().Unix()},
		{NodeID: "n", SessionID: "failed", Harness: "pi", Model: "bad", Outcome: protocol.OutcomeFailed, EndedAt: s.now().Unix()},
	} {
		if err := s.RecordWorkerRun(run); err != nil {
			t.Fatal(err)
		}
	}
	tr, ok, err := s.TrackRecord("n", "pi", "m", 0)
	if err != nil || !ok || tr.Infra != 1 || tr.Failed != 0 || !strings.Contains(tr.Line(), "1 infra") {
		t.Fatalf("track: %+v %v %v", tr, ok, err)
	}
	failed, err := s.RecentWorkerFailures("n", "pi")
	if err != nil {
		t.Fatal(err)
	}
	if failed["m"] || !failed["bad"] {
		t.Fatalf("recent failures: %v", failed)
	}
	log, err := s.WorkerLog(20)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range log {
		if row.SessionID == "infra" && row.Status == "infra" {
			found = true
		}
	}
	if !found {
		t.Fatalf("worker log: %+v", log)
	}
}

func TestTrackAuthBlockedWithoutFailurePenalty(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	if err := s.RecordModelAuthFailure("n", "opencode", "p/m"); err != nil {
		t.Fatal(err)
	}
	blocked, err := s.ModelAuthBlocked("n", "opencode", "p/m")
	if err != nil || !blocked {
		t.Fatalf("auth blocked: %v %v", blocked, err)
	}
	failed, err := s.FailedModels("n", "opencode")
	if err != nil || len(failed) != 0 {
		t.Fatalf("penalty: %v %v", failed, err)
	}
}

// recordStruggledRuns records struggleNoticeWorkers runs of model, each from a
// different worker, that all failed enough tool calls to show the notice.
func recordStruggledRuns(t *testing.T, s *Store, model string) {
	t.Helper()
	for i := 0; i < struggleNoticeWorkers; i++ {
		err := s.RecordWorkerRun(protocol.WorkerRun{NodeID: "n1", SessionID: "s_struggle_" + strconv.Itoa(i),
			Harness: "opencode", Model: model, Outcome: protocol.OutcomeComplete,
			Struggle: &protocol.Struggle{Trace: "transcript", Failed: protocol.StruggleFailedThreshold}})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// The struggle notice goes to the agent-net repo lead: the struggles come from
// agent-net's own tooling. The chief of staff gets it only when that repo has
// no lead.
func TestStruggleNoticeGoesToAgentNetLead(t *testing.T) {
	t.Parallel()
	s, _, chief, _, node := chiefRig(t)
	leadSess, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "agent-net-lead", Name: "agent-net-lead"})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE sessions SET online=1, archived_at=0 WHERE id='` + leadSess + `'`,
		`INSERT INTO agents(id,display_name,lead_session,created_at,updated_at) VALUES('a_agent_net_lead','agent-net-lead','` + leadSess + `',1,1)`,
		`INSERT INTO repos(id,display_name,lead_agent_id,created_at,updated_at) VALUES('agent-net','agent-net','a_agent_net_lead',1,1)`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	const model = "opencode-go/deepseek-v4.1-flash"
	recordStruggledRuns(t, s, model)

	prefix := ownerItemKeyPrefix + "struggle:" + model + ":"
	if got := struggleNoticesTo(t, s, leadSess, prefix); len(got) != 1 {
		t.Fatalf("%d struggle notices to the agent-net lead, want 1: %+v", len(got), messagesTo(t, s, leadSess))
	}
	if got := struggleNoticesTo(t, s, chief, prefix); len(got) != 0 {
		t.Fatalf("%d struggle notices to the chief while agent-net has a lead, want 0", len(got))
	}
}

// Without a lead for the agent-net repo, the struggle notice goes to the chief.
func TestStruggleNoticeFallsBackToChiefWithoutAgentNetLead(t *testing.T) {
	t.Parallel()
	s, _, chief, _, _ := chiefRig(t)
	const model = "claude-haiku-5-5:xhigh"
	recordStruggledRuns(t, s, model)

	prefix := ownerItemKeyPrefix + "struggle:" + model + ":"
	if got := struggleNoticesTo(t, s, chief, prefix); len(got) != 1 {
		t.Fatalf("%d struggle notices to the chief, want 1: %+v", len(got), messagesTo(t, s, chief))
	}
}

// struggleNoticesTo returns the messages to session whose idempotency key
// starts with prefix.
func struggleNoticesTo(t *testing.T, s *Store, session, prefix string) []sentToChief {
	t.Helper()
	var out []sentToChief
	for _, m := range messagesTo(t, s, session) {
		if strings.HasPrefix(m.key, prefix) {
			out = append(out, m)
		}
	}
	return out
}
