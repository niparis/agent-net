package workers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// orchestration is a coordinator with a fake gateway around it: one online
// Codex machine "n1", the session that asks for workers, and the workers it
// has. Set calls before the first use to answer the machine's frames.
type orchestration struct {
	s  *Store
	c  *Coordinator
	db *sql.DB

	sql atomic.Int64 // statements the store ran

	mu       sync.Mutex
	agents   map[string]protocol.AgentView
	offline  map[string]bool
	calls    []string
	answer   func(method string, payload any) (any, error)
	events   []string
	settings atomic.Int64 // settings reads
}

// listedBox is codexBox with the models its Codex lists.
func listedBox() *protocol.NodeView {
	n := codexBox()
	n.Harnesses[0].Models = []string{"gpt-6.1-terra", "gpt-6.1-sol"}
	return n
}

// countingDB counts the statements that reach the database.
type countingDB struct {
	db *sql.DB
	n  *atomic.Int64
}

func (d countingDB) QueryRow(q string, args ...any) *sql.Row {
	d.n.Add(1)
	return d.db.QueryRow(q, args...)
}

func (d countingDB) Query(q string, args ...any) (*sql.Rows, error) {
	d.n.Add(1)
	return d.db.Query(q, args...)
}

func (d countingDB) Exec(q string, args ...any) (sql.Result, error) {
	d.n.Add(1)
	return d.db.Exec(q, args...)
}

func (d countingDB) Begin() (*sql.Tx, error) {
	d.n.Add(1)
	return d.db.Begin()
}

func (d countingDB) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	d.n.Add(1)
	return d.db.ExecContext(ctx, q, args...)
}

func (d countingDB) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	d.n.Add(1)
	return d.db.QueryContext(ctx, q, args...)
}

func (d countingDB) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	d.n.Add(1)
	return d.db.QueryRowContext(ctx, q, args...)
}

func (d countingDB) PrepareContext(ctx context.Context, q string) (*sql.Stmt, error) {
	d.n.Add(1)
	return d.db.PrepareContext(ctx, q)
}

func openOrchestration(t *testing.T) *orchestration {
	t.Helper()
	o := &orchestration{agents: map[string]protocol.AgentView{}, offline: map[string]bool{}}
	base := openTestStore(t, nil)
	o.db = base.db.(*sql.DB)
	storeDeps := base.deps
	storeDeps.Agents = func(protocol.QueryAgents) ([]protocol.AgentView, error) { return nil, nil }
	storeDeps.Settings = func() (settings.Snapshot, error) {
		o.settings.Add(1)
		return settings.Snapshot{}, nil
	}
	o.s = NewStore(countingDB{o.db, &o.sql}, storeDeps)
	o.agents["s_owner"] = protocol.AgentView{SessionID: "s_owner", NodeID: "n1", Harness: "claude"}
	launch := true
	node := *listedBox()
	node.Online, node.Launch = true, &launch
	o.c = NewCoordinator(o.s, withCallerRule(CoordDeps{
		Now: o.s.now,
		Event: func(kind, _, _, _, _ string) {
			o.mu.Lock()
			defer o.mu.Unlock()
			o.events = append(o.events, kind)
		},
		Nodes: func() ([]protocol.NodeView, error) { return []protocol.NodeView{node}, nil },
		NodesInfo: func() (protocol.NodesInfo, error) {
			return protocol.NodesInfo{Nodes: []protocol.NodeView{node}}, nil
		},
		NodeOnline: func(id string) bool { return !o.offline[id] },
		NodeConn: func(id string) NodeCall {
			if o.offline[id] {
				return nil
			}
			return o.call
		},
		NodeLoads: func(time.Time) map[string]NodeLoad {
			return map[string]NodeLoad{"n1": {RoomKnown: true, Load: protocol.WorkerLoad{Room: protocol.RoomOK}}}
		},
		NodeInFlight: func(string) int { return 0 },
		LaunchSlot:   func(string) func() { return func() {} },
		Agent: func(id string) (protocol.AgentView, bool, error) {
			a, ok := o.agents[id]
			return a, ok, nil
		},
		WorkerForContinue: func(ref, _ string) (protocol.AgentView, bool, error) {
			a, ok := o.agents[ref]
			return a, ok, nil
		},
		SessionNode: func(id string) (string, error) { return o.agents[id].NodeID, nil },
		DisplayName: func(id string) string { return id },
		Projects: func(string) ([]protocol.ProjectView, error) {
			return []protocol.ProjectView{{Name: "demo", NodeID: "n1", Hostname: "box", Path: "/repo/demo"}}, nil
		},
		WorkerPermissions:        func(string, string) (string, error) { return "sandboxed", nil },
		ModelUsage:               func(string, string, time.Duration) (map[string]int, error) { return nil, nil },
		FailedModels:             func(string, string) (map[string]time.Time, error) { return nil, nil },
		SucceededModels:          func(string, string) (map[string]time.Time, error) { return nil, nil },
		ModelAuthBlocked:         func(string, string, string) (bool, error) { return false, nil },
		SetWorkerRunActive:       func(string, string, ...int) error { return nil },
		SetWorkerSessionEnded:    func(string, string, ...int) error { return nil },
		WithdrawForStoppedWorker: func(string) ([]protocol.Message, error) { return nil, nil },
		SkipBriefChecks:          func() bool { return true },
		Pairs:                    func(...any) string { return "" },
	}))
	t.Cleanup(o.c.Close)
	return o
}

// call is the machine's end of a frame.
func (o *orchestration) call(_ context.Context, method string, payload any) (json.RawMessage, error) {
	o.mu.Lock()
	o.calls = append(o.calls, method)
	o.mu.Unlock()
	var out any
	if o.answer != nil {
		var err error
		if out, err = o.answer(method, payload); err != nil {
			return nil, err
		}
	}
	return json.Marshal(out)
}

func (o *orchestration) profiles(t *testing.T, models ...string) {
	t.Helper()
	for _, m := range models {
		if err := o.s.AddWorkerProfile(protocol.WorkerProfile{Name: m, Harness: "codex", Model: m, Effort: "high"}, "owner"); err != nil {
			t.Fatal(err)
		}
	}
}

func (o *orchestration) worker(id string, a protocol.WorkerAssessment) {
	o.agents[id] = protocol.AgentView{SessionID: id, NodeID: "n1", Hostname: "box", Harness: "codex", Model: "gpt-6.1-terra",
		Worker: &protocol.WorkerInfo{Owner: "s_owner", Project: "demo", Assessment: &a}}
}

func (o *orchestration) sessionRow(t *testing.T, id string) {
	t.Helper()
	if _, err := o.db.Exec(`INSERT INTO sessions(id,node_id,harness,native_id,last_seen,worker) VALUES(?,'n1','codex',?,0,'{"owner":"s_owner"}')`, id, id); err != nil {
		t.Fatal(err)
	}
}

// The judge and a role are picked for the machine that asks, through the same
// gate as a worker. A role never runs on Pi.
func TestPickDifficultyJudgeAndRole(t *testing.T) {
	t.Parallel()
	o := openOrchestration(t)
	o.profiles(t, "gpt-6.1-terra")
	judge, err := o.c.PickDifficultyJudge("n1", protocol.DifficultyJudgePick{})
	if err != nil || judge.Harness != "codex" || judge.Model == "" || judge.Machine != "box" {
		t.Fatalf("judge pick = %+v, %v", judge, err)
	}
	role, err := o.c.PickRole("n1", protocol.RolePickRequest{Role: protocol.RoleMerger,
		Candidates: []protocol.RoleModel{{Harness: "pi", Model: "x"}, {Harness: "codex", Model: "gpt-6.1-sol"}}})
	if err != nil || role.Harness != "codex" || role.Model != "gpt-6.1-sol" || !strings.Contains(role.Note, protocol.PiRoleReason) {
		t.Fatalf("role pick = %+v, %v", role, err)
	}
	if _, err := o.c.PickRole("n9", protocol.RolePickRequest{Role: protocol.RoleMerger}); !errors.As(err, new(Rejection)) {
		t.Fatalf("unknown node: %v", err)
	}
}

// The builder records why each profile is out, and the family rule refuses
// when it leaves nothing.
func TestCandidateBuilderFilterFamiliesAndRoster(t *testing.T) {
	t.Parallel()
	o := openOrchestration(t)
	profiles := []protocol.WorkerProfile{
		{Name: "terra", Harness: "codex", Model: "gpt-6.1-terra"},
		{Name: "elsewhere", Harness: "opencode", Model: "opencode/free-one"},
	}
	roster := NewNotStartedRoster()
	candidates, _, _, err := o.c.WorkerModelCandidatesWith(&CandidateFacts{}, roster, listedBox(), profiles, protocol.WorkerProviders{}, nil, "")
	if err != nil || len(candidates) != 1 || candidates[0].Name != "terra" {
		t.Fatalf("candidates = %+v, %v", candidates, err)
	}
	if _, _, err := FilterWorkerFamilies(candidates, []string{"openai"}, roster); err == nil || !strings.Contains(err.Error(), "available families: openai") {
		t.Fatalf("family filter: %v", err)
	}
	want := "  terra: removed by family filter (openai)\n  elsewhere: harness opencode is not installed on box"
	if got := roster.Format(); got != want {
		t.Fatalf("roster = %q, want %q", got, want)
	}
}

// A continue keeps a model that still qualifies and moves off one the owner
// paused.
func TestRepickContinueRules(t *testing.T) {
	t.Parallel()
	o := openOrchestration(t)
	o.profiles(t, "gpt-6.1-terra", "gpt-6.1-sol")
	for _, model := range []string{"gpt-6.1-terra", "gpt-6.1-sol"} {
		score := 55.0
		if _, err := o.s.SetModelScore(model, "high", &score, "owner"); err != nil {
			t.Fatal(err)
		}
	}
	kept, err := o.c.repickContinue(listedBox(), nil, "codex", "gpt-6.1-terra:high", "", false)
	if err != nil || kept.moved || kept.note != "" {
		t.Fatalf("a qualifying model: %+v, %v", kept, err)
	}
	zero := 0.0
	if _, err := o.s.SetModelScore("gpt-6.1-terra", "high", &zero, "owner"); err != nil {
		t.Fatal(err)
	}
	moved, err := o.c.repickContinue(listedBox(), nil, "codex", "gpt-6.1-terra:high", "", false)
	if err != nil || !moved.moved || !strings.HasPrefix(moved.model, "gpt-6.1-sol") || !strings.HasPrefix(moved.note, "continue moved from codex gpt-6.1-terra") {
		t.Fatalf("a paused model: %+v, %v", moved, err)
	}
}

// Placement takes the machine with room, a launch the machine refuses moves to
// the next candidate, and a continue with new work is judged before the pick.
func TestStartHeadroomRetryAndContinueJudge(t *testing.T) {
	t.Parallel()
	o := openOrchestration(t)
	o.profiles(t, "gpt-6.1-terra", "gpt-6.1-sol")
	for _, model := range []string{"gpt-6.1-terra", "gpt-6.1-sol"} {
		score := 55.0
		if _, err := o.s.SetModelScore(model, "high", &score, "owner"); err != nil {
			t.Fatal(err)
		}
	}

	yes := true
	byID := func(id string) *protocol.NodeView {
		return &protocol.NodeView{NodeID: id, Online: true, Launch: &yes, Harnesses: []protocol.HarnessInfo{{Name: "codex"}}}
	}
	keep, note, missing := o.c.MostHeadroom([]protocol.ProjectView{{NodeID: "n2", Hostname: "far"}, {NodeID: "n1", Hostname: "box"}}, byID, "codex")
	if len(keep) != 1 || keep[0].NodeID != "n1" || missing || !strings.Contains(note, "picked box") {
		t.Fatalf("headroom: %+v %q %v", keep, note, missing)
	}

	var launched []string
	var continued protocol.WorkerContinue
	o.answer = func(method string, payload any) (any, error) {
		switch method {
		case "worker.launch":
			launched = append(launched, payload.(protocol.WorkerLaunch).Model)
			if len(launched) == 1 {
				return nil, errors.New("Model unavailable: not here")
			}
			return protocol.WorkerLaunched{SessionID: "s_new", WorkerID: "w1"}, nil
		case "cto.worker_capabilities":
			return map[string]bool{"continue_judge": true}, nil
		case "worker.continue_judge":
			return protocol.WorkerContinueBrief{Assessment: &protocol.WorkerAssessment{Label: "hard", Confidence: "high"}}, nil
		case "worker.continue":
			continued = payload.(protocol.WorkerContinue)
			return protocol.WorkerContinued{SessionID: "s_cont", Harness: continued.Harness, Model: continued.Model}, nil
		}
		return nil, nil
	}
	frame := protocol.WorkerStartFrame{Owner: "s_owner", Level: "normal"}
	frame.Project, frame.Task = "demo", "do it"
	ans, err := o.c.StartFrame(t.Context(), "n1", frame)
	if err != nil || ans.SessionID != "s_new" || len(launched) != 2 || launched[0] == launched[1] || !strings.Contains(ans.ModelNote, "launch failed on codex "+launched[0]) {
		t.Fatalf("launch retry: %+v, %v, launched %v", ans, err, launched)
	}

	o.worker("s_old", protocol.WorkerAssessment{Label: "normal", Confidence: "high"})
	again := protocol.WorkerStartFrame{Owner: "s_owner"}
	again.Continue, again.Task = "s_old", "and more"
	ans, err = o.c.StartFrame(t.Context(), "n1", again)
	if err != nil || ans.SessionID != "s_cont" || !continued.TaskJudged || continued.Assessment == nil || continued.Assessment.Label != "hard" {
		t.Fatalf("continue: %+v, %v, sent %+v", ans, err, continued)
	}
}

func TestStartPickNoteNamesExcludedCursorProviderOnce(t *testing.T) {
	t.Parallel()
	o := openOrchestration(t)
	o.profiles(t, "gpt-6.1-terra")
	for _, profile := range []protocol.WorkerProfile{
		{Name: "muse cursor", Harness: "cursor", Model: "muse-ember-1.1-xhigh", Effort: "xhigh"},
		{Name: "composer cursor", Harness: "cursor", Model: "composer-2.5"},
		{Name: "opus cursor", Harness: "cursor", Model: "claude-4.5-opus"},
	} {
		if err := o.s.AddWorkerProfile(profile, "owner"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := o.s.SetWorkerProviders(protocol.WorkerProviders{Providers: []string{"codex"}}, "owner"); err != nil {
		t.Fatal(err)
	}

	node := *listedBox()
	launch := true
	node.Online, node.Launch = true, &launch
	node.Harnesses = append(node.Harnesses, protocol.HarnessInfo{
		Name: "cursor", SignedIn: "yes", Models: []string{"muse-ember-1.1-xhigh", "composer-2.5", "claude-4.5-opus"},
	})
	o.c.deps.NodesInfo = func() (protocol.NodesInfo, error) {
		return protocol.NodesInfo{Nodes: []protocol.NodeView{node}}, nil
	}
	o.answer = func(method string, payload any) (any, error) {
		if method == "worker.launch" {
			return protocol.WorkerLaunched{SessionID: "s_new", WorkerID: "w1"}, nil
		}
		return nil, nil
	}

	frame := protocol.WorkerStartFrame{Owner: "s_owner", Level: "normal",
		Assessment: &protocol.WorkerAssessment{Label: "normal", Confidence: "high"}}
	frame.Project, frame.Task = "demo", "do it"
	answer, err := o.c.StartFrame(t.Context(), "n1", frame)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	want := "cursor skipped on box: provider cursor is not in your worker providers"
	if count := strings.Count(answer.ModelNote, want); count != 1 {
		t.Fatalf("model note has %d copies of %q: %s", count, want, answer.ModelNote)
	}
}

// With nothing waiting, no queue path reads the database or the settings. A
// waiting start is then numbered, listed and removed once.
func TestQueueZeroSQLFastPathsAndLifecycle(t *testing.T) {
	t.Parallel()
	o := openOrchestration(t)
	o.sql.Store(0)
	o.c.WakeQueue()
	o.c.DrainQueue(t.Context())
	if err := o.c.DropQueuedAfter("s"); err != nil {
		t.Fatal(err)
	}
	if waits, err := o.c.ResumeIsQueued("s"); err != nil || waits {
		t.Fatalf("ResumeIsQueued = %v, %v", waits, err)
	}
	if list, err := o.c.QueuedStarts(); err != nil || list != nil {
		t.Fatalf("QueuedStarts = %v, %v", list, err)
	}
	cands := []protocol.ProjectView{{NodeID: "n1"}}
	if keep, err := o.c.WorkerQueueCandidates(t.Context(), cands, nil); err != nil || len(keep) != 1 {
		t.Fatalf("WorkerQueueCandidates = %v, %v", keep, err)
	}
	if n, read := o.sql.Load(), o.settings.Load(); n != 0 || read != 0 {
		t.Fatalf("an empty queue ran %d statements and %d settings reads", n, read)
	}

	frame := protocol.WorkerStartFrame{Owner: "s_owner"}
	frame.Project = "demo"
	first, err := o.c.EnqueueWorker(t.Context(), "n1", frame)
	if err != nil || first.Position != 1 || !first.Queued {
		t.Fatalf("first = %+v, %v", first, err)
	}
	second, err := o.c.EnqueueWorker(t.Context(), "n1", frame)
	if err != nil || second.Position != 2 {
		t.Fatalf("second = %+v, %v", second, err)
	}
	if list, err := o.c.QueuedStarts(); err != nil || len(list) != 2 || list[1].QueueID != second.QueueID {
		t.Fatalf("QueuedStarts = %+v, %v", list, err)
	}
	for _, want := range []bool{true, false} {
		if removed, err := o.c.DeleteQueuedStart(first.QueueID); err != nil || removed != want {
			t.Fatalf("delete = %v, %v, want %v", removed, err, want)
		}
	}
	if n := o.c.queueCount().Load(); n != 1 {
		t.Fatalf("count = %d", n)
	}
}

// A stop to a silent machine stays pending until it answers, a restart under
// way is visible, and a busy or broken start answers retryable.
func TestStopPendingStopsResumeAndRetryableErrors(t *testing.T) {
	t.Parallel()
	o := openOrchestration(t)
	o.worker("s_w", protocol.WorkerAssessment{})
	o.sessionRow(t, "s_w")

	o.answer = func(string, any) (any, error) { return nil, ErrNodeGone }
	out, err := o.c.Stop(t.Context(), "n1", protocol.WorkerStopFrame{Session: "s_w", Requester: "s_owner"})
	if err != nil || out["pending"] != true {
		t.Fatalf("stop = %v, %v", out, err)
	}
	o.answer = nil
	o.c.ApplyPendingStops(t.Context(), "n1", o.call)
	if stops, err := o.s.PendingWorkerStops("n1"); err != nil || len(stops) != 0 {
		t.Fatalf("pending stops = %v, %v", stops, err)
	}

	// A restart under way, held open by a machine that has not answered.
	o.worker("s_ended", protocol.WorkerAssessment{})
	release := make(chan struct{})
	o.answer = func(string, any) (any, error) {
		<-release
		return protocol.WorkerResumeResult{}, nil
	}
	o.c.deps.GoBackground = func(fn func(context.Context)) bool { go fn(context.Background()); return true }
	o.c.deps.ResumeAnswerWait = func() time.Duration { return time.Millisecond }
	_, done, err := o.c.ResumeEndedWorker(t.Context(), "n1", protocol.MsgSend{Sender: "s_owner", Recipient: "s_ended", Type: protocol.TypeRequest})
	if err != nil || done == nil || !o.c.IsResuming("s_ended") {
		t.Fatalf("resume: done %v, resuming %v, %v", done != nil, o.c.IsResuming("s_ended"), err)
	}
	close(release)
	o.c.SettleResume(t.Context(), protocol.MsgSend{}, "", done)
	deadline := time.Now().Add(5 * time.Second)
	for o.c.IsResuming("s_ended") {
		if time.Now().After(deadline) {
			t.Fatal("the restart is still marked")
		}
		time.Sleep(time.Millisecond)
	}

	// A start another call relays is retryable and still a refusal.
	if err := o.s.TrackWorkerStart("q_busy", "n1", "s_owner", "demo", "codex", ""); err != nil {
		t.Fatal(err)
	}
	if err := o.s.StartSession("n1", "q_busy", "s_w"); err != nil {
		t.Fatal(err)
	}
	if won, err := o.s.ClaimStart("n1", "q_busy"); err != nil || !won {
		t.Fatalf("claim: %v %v", won, err)
	}
	err = o.c.QueuedStart(t.Context(), "n1", protocol.WorkerQueuedStart{Ref: "q_busy", Owner: "s_owner", SessionID: "s_w"})
	if !errors.As(err, new(protocol.RetryableError)) || !errors.As(err, new(Rejection)) {
		t.Fatalf("busy start: %v (%T)", err, err)
	}
	// A storage fault is not a refusal: the machine may report again.
	if _, err := o.db.Exec(`DROP TABLE worker_starts`); err != nil {
		t.Fatal(err)
	}
	err = o.c.NotStarted(t.Context(), "n1", protocol.WorkerNotStarted{Ref: "q_busy"})
	if !errors.As(err, new(protocol.RetryableError)) || errors.As(err, new(Rejection)) {
		t.Fatalf("storage fault: %v (%T)", err, err)
	}
}
