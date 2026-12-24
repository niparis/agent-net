package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestScoresOwnerGate(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "/usr/bin/pi", exe: "/opt/pi"})
	pi, _ := helloPi(t, n, "p1", "/w/p", false)
	score := 42.0
	if _, err := pi.call(protocol.OpScoresSet, protocol.ScoreSetRequest{Model: "model", Score: &score}); err == nil || !strings.Contains(err.Error(), "only available to the owner") {
		t.Fatalf("gate: %v", err)
	}
	cli := cliClient(t, n)
	cli.mustCall(protocol.OpScoresSet, protocol.ScoreSetRequest{Model: "model", Score: &score})
	var out []protocol.ModelScore
	raw := cli.mustCall(protocol.OpScoresGet, nil)
	if err := json.Unmarshal(raw, &out); err != nil || len(out) != 1 || out[0].Score != score {
		t.Fatalf("scores: %+v %v", out, err)
	}
}

func TestCTOScoreSetByEffort(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	cli := cliClient(t, n)
	ctx := context.Background()
	if err := n.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	words := "set the sonnet effort scores"
	ctoOwnerSays(t, n.d, "please "+words)
	for _, body := range []string{
		`{"area":"score","model":"claude-sonnet-5-6","effort":"medium","score":49,"owner_words":"` + words + `"}`,
		`{"area":"score","model":"claude-sonnet-5-6","effort":"high","score":54,"owner_words":"` + words + `"}`,
		`{"area":"score","model":"claude-sonnet-5-6","effort":"xhigh","score":57,"owner_words":"` + words + `"}`,
	} {
		if _, err := n.d.runCTOToolRaw(ctx, "settings_change", json.RawMessage(body)); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
	}
	var scores []protocol.ModelScore
	if err := json.Unmarshal(cli.mustCall(protocol.OpScoresGet, nil), &scores); err != nil {
		t.Fatal(err)
	}
	want := map[string]float64{"medium": 49, "high": 54, "xhigh": 57}
	if len(scores) != len(want) {
		t.Fatalf("scores = %+v", scores)
	}
	for _, s := range scores {
		if s.Match != "claude-sonnet-5-6" || s.Score != want[s.Effort] || s.Source != "owner" {
			t.Fatalf("score = %+v", s)
		}
	}
	body := `{"area":"score","model":"claude-sonnet-5-6","effort":"high","owner_words":"` + words + `"}`
	if _, err := n.d.runCTOToolRaw(ctx, "settings_change", json.RawMessage(body)); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(cli.mustCall(protocol.OpScoresGet, nil), &scores); err != nil {
		t.Fatal(err)
	}
	if len(scores) != 2 {
		t.Fatalf("after clearing high, scores = %+v", scores)
	}
	for _, s := range scores {
		if s.Effort == "high" {
			t.Fatalf("high was not cleared: %+v", scores)
		}
	}
}

func TestDifficultyOwnerGate(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "/usr/bin/pi", exe: "/opt/pi"})
	pi, _ := helloPi(t, n, "p1", "/w/p", false)
	if _, err := pi.call("difficulty_set", map[string]float64{"hard": 45}); err == nil || !strings.Contains(err.Error(), "only available to the owner") {
		t.Fatalf("gate: %v", err)
	}
	cli := cliClient(t, n)
	cli.mustCall("difficulty_set", map[string]float64{"hard": 45})
	raw := cli.mustCall("difficulty_get", nil)
	var out map[string]float64
	if err := json.Unmarshal(raw, &out); err != nil || out["hard"] != 45 {
		t.Fatalf("got %s: %v", raw, err)
	}
}

func TestWorkerRotationOwnerGate(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "/usr/bin/pi", exe: "/opt/pi"})
	pi, _ := helloPi(t, n, "p1", "/w/p", false)
	if _, err := pi.call(protocol.OpWorkerRotationGet, nil); err == nil || !strings.Contains(err.Error(), "only available to the owner") {
		t.Fatalf("gate: %v", err)
	}
	cli := cliClient(t, n)
	raw := cli.mustCall(protocol.OpWorkerRotationGet, nil)
	var out protocol.WorkerRotation
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Levels) != 0 {
		t.Fatalf("rotation: %s %v", raw, err)
	}
}

func TestPickerGetOwnerGate(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "/usr/bin/pi", exe: "/opt/pi"})
	pi, _ := helloPi(t, n, "p1", "/w/p", false)
	if _, err := pi.call(protocol.OpPickerGet, nil); err == nil || !strings.Contains(err.Error(), "only available to the owner") {
		t.Fatalf("gate: %v", err)
	}
	cli := cliClient(t, n)
	raw := cli.mustCall(protocol.OpPickerGet, nil)
	var out protocol.PickerAnalysis
	if err := json.Unmarshal(raw, &out); err != nil || out.Tasks != 0 || out.Settings != protocol.DefaultPickerSettings() || len(out.Buckets) != 12 {
		t.Fatalf("picker: %s %v", raw, err)
	}
}

func TestScoresWeeklyOwnerGate(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "/usr/bin/pi", exe: "/opt/pi"})
	pi, _ := helloPi(t, n, "p1", "/w/p", false)
	if _, err := pi.call(protocol.OpScoresWeekly, nil); err == nil || !strings.Contains(err.Error(), "only available to the owner") {
		t.Fatalf("gate: %v", err)
	}
	cli := cliClient(t, n)
	raw := cli.mustCall(protocol.OpScoresWeekly, nil)
	var out []protocol.ScoresWeeklyRow
	if err := json.Unmarshal(raw, &out); err != nil || len(out) != 8 {
		t.Fatalf("weekly: %s %v", raw, err)
	}
}

func TestWorkerProvidersOwnerGate(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "/usr/bin/pi", exe: "/opt/pi"})
	pi, _ := helloPi(t, n, "p1", "/w/p", false)
	q := protocol.WorkerProviders{Providers: []string{"openrouter"}}
	if _, err := pi.call(protocol.OpWorkerProvidersSet, q); err == nil || !strings.Contains(err.Error(), "only available to the owner") {
		t.Fatalf("gate: %v", err)
	}
	cli := cliClient(t, n)
	cli.mustCall(protocol.OpWorkerProvidersSet, q)
	raw := cli.mustCall(protocol.OpWorkerProvidersGet, nil)
	var out protocol.WorkerProviders
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Providers) != 1 || out.Providers[0] != "openrouter" {
		t.Fatalf("got %s %v", raw, err)
	}
}

func TestProtectedProvidersOwnerGate(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "/usr/bin/pi", exe: "/opt/pi"})
	pi, _ := helloPi(t, n, "p1", "/w/p", false)
	q := protocol.ProtectedProviders{Providers: []string{"anthropic"}, Reason: "orchestrator"}
	if _, err := pi.call(protocol.OpProtectedProvidersSet, q); err == nil || !strings.Contains(err.Error(), "only available to the owner") {
		t.Fatalf("gate: %v", err)
	}
	cli := cliClient(t, n)
	cli.mustCall(protocol.OpProtectedProvidersSet, q)
	raw := cli.mustCall(protocol.OpProtectedProvidersGet, nil)
	var out protocol.ProtectedProviders
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Providers) != 1 || out.Providers[0] != "anthropic" || out.Reason != q.Reason {
		t.Fatalf("got %s %v", raw, err)
	}
}

func TestWorkerFloorsOwnerGate(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "/usr/bin/pi", exe: "/opt/pi"})
	pi, _ := helloPi(t, n, "p1", "/w/p", false)
	q := protocol.WorkerFloors{Floors: map[string]int{"anthropic": 40}}
	if _, err := pi.call(protocol.OpWorkerFloorsSet, q); err == nil || !strings.Contains(err.Error(), "only available to the owner") {
		t.Fatalf("gate: %v", err)
	}
	cli := cliClient(t, n)
	cli.mustCall(protocol.OpWorkerFloorsSet, q)
	raw := cli.mustCall(protocol.OpWorkerFloorsGet, nil)
	var out protocol.WorkerFloors
	if err := json.Unmarshal(raw, &out); err != nil || out.Floors["anthropic"] != 40 {
		t.Fatalf("got %s %v", raw, err)
	}
}
