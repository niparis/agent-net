package workers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/model"
	"github.com/niparis/agent-net/internal/protocol"
)

// openTestCoordinator makes a worker store and a coordinator over it. A deps
// field left nil is filled with the store's fixed clock.
func openTestCoordinator(t *testing.T, deps CoordDeps) (*Store, *Coordinator) {
	t.Helper()
	s := openTestStore(t, nil)
	if deps.Now == nil {
		deps.Now = s.now
	}
	c := NewCoordinator(s, withCallerRule(deps))
	t.Cleanup(c.Close)
	return s, c
}

// withCallerRule fills the two caller hooks that the gateway always sets, when a
// test leaves them out. The gateway decides the rule (decision 0250), so the
// machine has no fallback for it, and a test that builds CoordDeps must say
// what the gateway would say. The fill is the rule as it was before 0250: only
// the recorded caller stands, and a move records nothing. A test that exercises
// a stand-in sets WorkerCallerStands itself.
func withCallerRule(deps CoordDeps) CoordDeps {
	if deps.WorkerCallerStands == nil {
		deps.WorkerCallerStands = func(owner, session string) (bool, error) { return session == owner, nil }
	}
	if deps.MoveWorkerCaller == nil {
		deps.MoveWorkerCaller = func(string, string) error { return nil }
	}
	return deps
}

func boolPtr(v bool) *bool { return &v }

// codexBox is one online machine that runs Codex and is signed in.
func codexBox() *protocol.NodeView {
	return &protocol.NodeView{NodeID: "n1", Hostname: "box", Harnesses: []protocol.HarnessInfo{{Name: "codex", SignedIn: "yes"}}}
}

// A model the owner paused is left out and named, a preview leaves the stored
// rotation alone, a start writes it, and Next walks the same list.
func TestChoosePausedRotationAndNext(t *testing.T) {
	t.Parallel()
	s, c := openTestCoordinator(t, CoordDeps{})
	node := codexBox()
	candidates := []protocol.WorkerModelCandidate{
		{Name: "terra", Harness: "codex", Model: "gpt-6.1-terra", DefaultEffort: "high", Provider: "codex"},
		{Name: "sol", Harness: "codex", Model: "gpt-6.1-sol", DefaultEffort: "high", Provider: "codex"},
		{Name: "paused", Harness: "opencode", Model: "deepseek/deepseek-v4.1-flash", DefaultEffort: "high", Provider: "opencode"},
	}
	scores := []protocol.ModelScore{{Match: "deepseek/deepseek-v4.1-flash", Score: 0, Source: "owner"}}
	before, err := s.WorkerRotation()
	if err != nil {
		t.Fatal(err)
	}
	preview, err := c.Choose(ChooseRequest{Purpose: model.PurposePreview, Node: node, Candidates: candidates, Difficulty: "normal", D: 2.5, Scores: scores})
	if err != nil {
		t.Fatal(err)
	}
	if preview.Choice.Model == "deepseek/deepseek-v4.1-flash" {
		t.Fatalf("a paused model was chosen: %+v", preview.Choice)
	}
	pausedNamed := false
	for _, skip := range preview.Skips {
		if skip.Check == checkPaused && skip.Candidate.Model == "deepseek/deepseek-v4.1-flash" && skip.Reason == protocol.PausedByOwner {
			pausedNamed = true
		}
	}
	if !pausedNamed {
		t.Fatalf("the paused model is not named: %+v", preview.Skips)
	}
	afterPreview, err := s.WorkerRotation()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, afterPreview) {
		t.Fatal("a preview wrote the rotation")
	}

	start, err := c.Choose(ChooseRequest{Purpose: model.PurposeWorkerAutomatic, Node: node, Candidates: candidates, Difficulty: "normal", D: 2.5, Scores: scores, Persist: true})
	if err != nil {
		t.Fatal(err)
	}
	if start.Choice.Model == "" {
		t.Fatalf("the start chose no model: %+v", start)
	}
	afterStart, err := s.WorkerRotation()
	if err != nil {
		t.Fatal(err)
	}
	if reflect.DeepEqual(before, afterStart) {
		t.Fatalf("a start did not write the rotation: %+v", afterStart)
	}

	fixed, err := c.Choose(ChooseRequest{Purpose: model.PurposeWorkerNamed, Node: node, Candidates: candidates[:2], Difficulty: "normal"})
	if err != nil {
		t.Fatal(err)
	}
	next, ok := fixed.Next()
	if !ok {
		t.Fatal("the list had a second candidate that can run now")
	}
	if next.Choice.Key() == fixed.Choice.Key() || next.Choice.Model != "gpt-6.1-sol" {
		t.Fatalf("Next chose %q after %q", next.Choice.Key(), fixed.Choice.Key())
	}
}

// The preview reads the same pick twice from its stored answer, and the model
// names fold into the rows the owner reads.
func TestQualityPreviewMemoAndFormatting(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ note, want string }{
		{"codex 5% ahead of pace (weekly, 40% used at 35% elapsed)", "codex 5% ahead of pace"},
		{"codex on pace (weekly, 40% used at 40% elapsed)", ""},
		{"", ""},
	} {
		if got := QualityPaceClause(tc.note); got != tc.want {
			t.Errorf("QualityPaceClause(%q) = %q, want %q", tc.note, got, tc.want)
		}
	}
	if got := QualityModelFamily("anthropic/claude-opus-5-5"); got != "opus" {
		t.Errorf("family = %q, want opus", got)
	}
	if got := QualityModelKey("gpt-6.1-terra:high"); got != "terra high" {
		t.Errorf("key = %q, want terra high", got)
	}

	var memo PreviewMemo
	s, c := openTestCoordinator(t, CoordDeps{
		PreviewMemoGet: memo.Get,
		PreviewMemoPut: memo.Put,
	})
	_ = s
	in := QualityPreviewInputs{
		Profiles: []protocol.WorkerProfile{
			{Name: "terra", Harness: "codex", Model: "gpt-6.1-terra", Effort: "high"},
			{Name: "sol", Harness: "codex", Model: "gpt-6.1-sol", Effort: "high"},
		},
		Providers: protocol.WorkerProviders{Providers: []string{"codex"}},
		Scores: []protocol.ModelScore{
			{Match: "gpt-6.1-terra", Effort: "high", Score: 60, Source: "owner"},
			{Match: "gpt-6.1-sol", Effort: "high", Score: 55, Source: "owner"},
		},
	}
	node := protocol.NodeView{NodeID: "n1", Hostname: "box", Online: true, Launch: boolPtr(true), Harnesses: []protocol.HarnessInfo{{Name: "codex", SignedIn: "yes"}}}
	build := func(*protocol.NodeView, []protocol.WorkerProfile, protocol.WorkerProviders, *protocol.Quotas) ([]protocol.WorkerModelCandidate, error) {
		return []protocol.WorkerModelCandidate{
			{Name: "terra", Harness: "codex", Model: "gpt-6.1-terra", DefaultEffort: "high", Provider: "codex"},
			{Name: "sol", Harness: "codex", Model: "gpt-6.1-sol", DefaultEffort: "high", Provider: "codex"},
		}, nil
	}
	picks, _, models, err := c.QualityPreview(in, node, build)
	if err != nil {
		t.Fatal(err)
	}
	if len(picks) != len(protocol.DifficultyLevels) || picks["normal"] == "" || models["normal"] == "" {
		t.Fatalf("preview picks = %v, models = %v", picks, models)
	}
	if memo.hits != 0 {
		t.Fatalf("the first call used %d stored answers", memo.hits)
	}
	again, _, _, err := c.QualityPreview(in, node, build)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(again, picks) {
		t.Fatalf("the stored answer differs: %v, %v", again, picks)
	}
	if memo.hits != 1 {
		t.Fatalf("the second call used %d stored answers, want 1", memo.hits)
	}
}

// The burn of each running provider reaches the reading, and a pick's run end
// keeps its tokens.
func TestWithQuotaBurnAndRecordPickRunEnd(t *testing.T) {
	t.Parallel()
	s, c := openTestCoordinator(t, CoordDeps{})
	if _, err := s.db.Exec(`INSERT INTO quota_blocks (node_id, provider, window_id, resets_at, at, window_seconds, budget_tokens) VALUES ('', 'codex', 'w1', 0, 1, 18000, 4000000)`); err != nil {
		t.Fatal(err)
	}
	agents := []protocol.AgentView{{SessionID: "s_run", Harness: "codex", Model: "gpt-6.1-terra",
		Worker: &protocol.WorkerInfo{ID: "w", StartedAt: 100, Tokens: 6_000_000}}}
	q := c.WithQuotaBurn(nil, agents)
	if q == nil || q.Burn == nil || len(q.Burn.ByProvider["codex"].Budgets) != 1 || len(q.Burn.ByProvider["codex"].Runs) != 1 {
		t.Fatalf("burn = %+v", q)
	}
	if got := c.WithQuotaBurn(nil, nil); got != nil {
		t.Fatalf("without a running worker the reading changed: %+v", got)
	}

	if _, err := s.db.Exec(`INSERT INTO worker_assessments(run_id,session_id,started_at,assessed_at,reasoning,scope,coupling,uncertainty,verification,risk,d,label,bottleneck,confidence,rules_version,judge_harness,judge_model,reasons,picker_label,error)
		VALUES('r1','s_run',1,1,0,0,0,0,0,0,1,'normal','','high','','','','','','')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO pick_quota(run_id,read) VALUES('r1','{}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO worker_runs(node_id,session_id,harness,model,outcome,ended_at,usage_in,usage_out,usage_cache_read)
		VALUES('n1','s_run','codex','gpt-6.1-terra','complete',200,1000,200,9000)`); err != nil {
		t.Fatal(err)
	}
	c.RecordPickRunEnd("n1", protocol.WorkerRun{SessionID: "s_run", Harness: "codex", Model: "gpt-6.1-terra", EndedAt: 200})
	var raw string
	if err := s.db.QueryRow(`SELECT run_end FROM pick_quota WHERE run_id='r1'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var end protocol.PickRunEnd
	if err := json.Unmarshal([]byte(raw), &end); err != nil {
		t.Fatal(err)
	}
	if end.EndedAt != 200 || end.Tokens.In != 1000 || end.Tokens.Out != 200 || end.Tokens.CacheRead != 9000 || end.Provider != "codex" {
		t.Fatalf("run end = %+v", end)
	}
}

// A profile's availability follows the live nodes, and the add action keeps
// its exact refusals.
func TestProfileActionValidationAndAvailability(t *testing.T) {
	t.Parallel()
	profiles := []protocol.WorkerProfile{{Name: "terra", Harness: "codex", Model: "gpt-6.1-terra", Effort: "high"}}
	nodes := []protocol.NodeView{{NodeID: "n1", Hostname: "box", Online: true,
		Harnesses: []protocol.HarnessInfo{{Name: "codex", SignedIn: "yes"}}}}
	got := WithWorkerProfileAvailability(profiles, nodes, nil)
	if len(got) != 1 || got[0].Available == nil || !*got[0].Available || !reflect.DeepEqual(got[0].MachinesChecked, []string{"box"}) {
		t.Fatalf("availability = %+v", got)
	}

	_, c := openTestCoordinator(t, CoordDeps{
		AgentStored: func(string) (protocol.AgentView, bool, error) {
			return protocol.AgentView{NodeID: "n1"}, true, nil
		},
		Nodes:          func() ([]protocol.NodeView, error) { return nodes, nil },
		NodesWithState: func() ([]protocol.NodeView, error) { return nodes, nil },
		NodeOnline:     func(string) bool { return true },
		ProfileCheckLimit: func() time.Duration {
			return 5 * time.Second
		},
		NodeConn: func(string) NodeCall {
			return func(context.Context, string, any) (json.RawMessage, error) {
				return json.Marshal(protocol.ModelListResult{Harnesses: []protocol.HarnessModels{{Name: "codex", Models: []string{"gpt-6.1-terra"}}}})
			}
		},
		ModelUsage:      func(string, string, time.Duration) (map[string]int, error) { return nil, nil },
		FailedModels:    func(string, string) (map[string]time.Time, error) { return nil, nil },
		SucceededModels: func(string, string) (map[string]time.Time, error) { return nil, nil },
	})
	frame := protocol.WorkerProfileFrame{WorkerProfileRequest: protocol.WorkerProfileRequest{Harness: "nope", Model: "m"}, Requester: "s1"}
	_, err := c.ProfileAction(context.Background(), "n1", "worker.profile.add", frame)
	var rej Rejection
	if !errors.As(err, &rej) || err.Error() != `unknown worker harness "nope"` {
		t.Fatalf("unknown harness error = %v", err)
	}
	frame.Harness, frame.Model = "codex", "codex/gpt-missing"
	_, err = c.ProfileAction(context.Background(), "n1", "worker.profile.add", frame)
	if !errors.As(err, &rej) || !strings.Contains(err.Error(), "no model in the list matches") {
		t.Fatalf("unlisted model error = %v", err)
	}
}

// agy writes the effort into the model id, so a loose name with an effort
// adds the effort to the id. An effort the machine does not list is refused
// with the efforts it does list, never replaced by another one.
func TestProfileAddAgyEffortPicksEffortID(t *testing.T) {
	t.Parallel()
	nodes := []protocol.NodeView{{NodeID: "n1", Hostname: "box", Online: true,
		Harnesses: []protocol.HarnessInfo{{Name: "agy", SignedIn: "yes"}}}}
	list := []string{"gemini-4-hydrogen-low", "gemini-4-hydrogen-medium", "gemini-4-hydrogen-high", "gemini-4-hydrogen-xhigh"}
	_, c := openTestCoordinator(t, CoordDeps{
		AgentStored: func(string) (protocol.AgentView, bool, error) {
			return protocol.AgentView{NodeID: "n1"}, true, nil
		},
		Nodes:          func() ([]protocol.NodeView, error) { return nodes, nil },
		NodesWithState: func() ([]protocol.NodeView, error) { return nodes, nil },
		NodeOnline:     func(string) bool { return true },
		NodeConn: func(string) NodeCall {
			return func(context.Context, string, any) (json.RawMessage, error) {
				return json.Marshal(protocol.ModelListResult{Harnesses: []protocol.HarnessModels{{Name: "agy", Models: list}}})
			}
		},
		ModelUsage:      func(string, string, time.Duration) (map[string]int, error) { return nil, nil },
		FailedModels:    func(string, string) (map[string]time.Time, error) { return nil, nil },
		SucceededModels: func(string, string) (map[string]time.Time, error) { return nil, nil },
	})
	frame := protocol.WorkerProfileFrame{WorkerProfileRequest: protocol.WorkerProfileRequest{Name: "hydrogen high", Harness: "agy", Model: "gemini-4-hydrogen", Effort: "high"}, Requester: "s1"}
	got, err := c.ProfileAction(context.Background(), "n1", "worker.profile.add", frame)
	if err != nil {
		t.Fatalf("add with effort high: %v", err)
	}
	if profile, ok := got.(protocol.WorkerProfile); !ok || profile.Model != "gemini-4-hydrogen-high" || profile.Effort != "high" {
		t.Fatalf("profile = %+v", got)
	}
	frame.Name, frame.Model, frame.Effort = "hydrogen suffix", "gemini-4-hydrogen-high", ""
	got, err = c.ProfileAction(context.Background(), "n1", "worker.profile.add", frame)
	if profile, ok := got.(protocol.WorkerProfile); err != nil || !ok || profile.Model != "gemini-4-hydrogen-high" || profile.Effort != "high" {
		t.Fatalf("suffix form = %+v, %v", got, err)
	}

	frame.Name, frame.Model, frame.Effort = "hydrogen max", "gemini-4-hydrogen", "max"
	_, err = c.ProfileAction(context.Background(), "n1", "worker.profile.add", frame)
	var rej Rejection
	if !errors.As(err, &rej) || !strings.Contains(err.Error(), "valid efforts: high, low, medium, xhigh") {
		t.Fatalf("unlisted effort error = %v", err)
	}
}

// A price fetch replaces the list and a failed one keeps it. A model that
// failed at launch is marked, and its request waits in the queue again unless
// the worker stopped.
func TestRefreshPricesAndModelUnavailable(t *testing.T) {
	t.Parallel()
	const good = `{"data":[{"id":"anthropic/claude-opus-5.5","pricing":{"prompt":"0.000004","completion":"0.00002"}}]}`
	var status int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(good))
	}))
	defer srv.Close()
	s := openTestStore(t, nil)
	stopped := false
	queued := 0
	c := NewCoordinator(s, withCallerRule(CoordDeps{
		WorkerStopped: func(string) (bool, error) { return stopped, nil },
		SessionNode:   func(string) (string, error) { return "n_owner", nil },
		EnqueueWorker: func(_ context.Context, nodeID string, f protocol.WorkerStartFrame) (protocol.WorkerStartAnswer, error) {
			queued++
			if nodeID != "n_owner" || f.After != "" {
				t.Fatalf("enqueue node %q after %q", nodeID, f.After)
			}
			return protocol.WorkerStartAnswer{QueueID: "q1"}, nil
		},
	}))
	t.Cleanup(c.Close)
	status = http.StatusOK
	if err := c.RefreshPrices(context.Background(), srv.URL); err != nil {
		t.Fatal(err)
	}
	list, _, err := s.StoredPrices()
	if err != nil || len(list) != 1 || list[0].Prompt != 4e-6 {
		t.Fatalf("prices = %+v, %v", list, err)
	}
	status = http.StatusBadGateway
	if err := c.RefreshPrices(context.Background(), srv.URL); err == nil {
		t.Fatal("a 502 must be an error")
	}
	if list, _, err := s.StoredPrices(); err != nil || len(list) != 1 {
		t.Fatalf("a failed fetch changed the prices: %+v, %v", list, err)
	}

	frame := protocol.WorkerStartFrame{WorkerStartRequest: protocol.WorkerStartRequest{Project: "alpha", Task: "x", Harness: "codex", Model: "gpt-6.1-terra"}}
	if err := s.TrackWorkerStart("ref1", "n1", "s_owner", "alpha", "codex", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.KeepStartRequest("ref1", frame); err != nil {
		t.Fatal(err)
	}
	report := protocol.WorkerModelUnavailable{Owner: "s_owner", Harness: "codex", Model: "gpt-6.1-terra", Ref: "ref1", Failure: "no login"}
	ans, err := c.ModelUnavailable(context.Background(), report, "n1")
	if err != nil || !ans.Queued || ans.QueueID != "q1" || queued != 1 {
		t.Fatalf("answer = %+v, %v, queued %d", ans, err, queued)
	}
	if failure, ok := s.ModelUnavailable("n1", "codex", "gpt-6.1-terra"); !ok || failure != "no login" {
		t.Fatalf("mark = %q %v", failure, ok)
	}
	stopped = true
	ans, err = c.ModelUnavailable(context.Background(), report, "n1")
	if err != nil || ans.Queued || queued != 1 {
		t.Fatalf("a stopped worker queued again: %+v, %v, queued %d", ans, err, queued)
	}
	if _, err := c.ModelUnavailable(context.Background(), protocol.WorkerModelUnavailable{}, "n1"); err == nil {
		t.Fatal("an empty report must be refused")
	}
}

// The settings writes keep their exact refusals, notify once after a change,
// and a store with no watcher is safe.
func TestSettingsWriteValidation(t *testing.T) {
	t.Parallel()
	notified := 0
	s := openTestStore(t, func(d *StoreDeps) { d.SettingsNotify = func() { notified++ } })
	if _, err := s.SetDifficultyMinimums(map[string]float64{"nope": 1}, "owner"); err == nil || err.Error() != "bad difficulty settings" {
		t.Fatalf("bad difficulty error = %v", err)
	}
	if _, err := s.SetDifficultyMinimums(map[string]float64{"hard": 45}, "owner"); err != nil {
		t.Fatal(err)
	}
	if notified != 1 {
		t.Fatalf("notified %d times after a change, want 1", notified)
	}
	if _, err := s.SetDifficultyMinimums(map[string]float64{"hard": 45}, "owner"); err != nil {
		t.Fatal(err)
	}
	if notified != 1 {
		t.Fatalf("notified %d times after the same value, want 1", notified)
	}
	if _, err := s.SetWorkerProviders(protocol.WorkerProviders{Providers: []string{"bad/name"}}, "owner"); err == nil || err.Error() != "bad provider" {
		t.Fatalf("bad provider error = %v", err)
	}
	many := make([]string, 129)
	for i := range many {
		many[i] = "p" + string(rune('a'+i%26))
	}
	if _, err := s.SetWorkerProviders(protocol.WorkerProviders{Providers: many}, "owner"); err == nil || err.Error() != "bad providers" {
		t.Fatalf("too many providers error = %v", err)
	}
	if _, err := s.SetProtectedProviders(protocol.ProtectedProviders{Reason: strings.Repeat("x", 5000)}, "owner"); err == nil || err.Error() != "bad protected providers" {
		t.Fatalf("bad protected providers error = %v", err)
	}
	if _, err := s.SetWorkerFloors(protocol.WorkerFloors{Floors: map[string]int{"anthropic": 96}}, "owner"); err == nil || err.Error() != "bad floor: must be 0-95" {
		t.Fatalf("bad floor error = %v", err)
	}
	clean := openTestStore(t, func(d *StoreDeps) { d.SettingsNotify = nil })
	if _, err := clean.SetWorkerProviders(protocol.WorkerProviders{Providers: []string{"codex"}}, "owner"); err != nil {
		t.Fatalf("a store with no watcher: %v", err)
	}
}
