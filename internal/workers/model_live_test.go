package workers

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A live list is read once and reused, the filter is applied on every read, and
// an offline machine is a refusal the caller sees.
func TestLiveModelsCachesAndFilters(t *testing.T) {
	calls := 0
	_, c := openTestCoordinator(t, CoordDeps{
		NodeConn: func(nodeID string) NodeCall {
			if nodeID != "n1" {
				return nil
			}
			return func(context.Context, string, any) (json.RawMessage, error) {
				calls++
				return json.Marshal(protocol.ModelListResult{Harnesses: []protocol.HarnessModels{
					{Name: "opencode", Models: []string{"a/one", "b/two"}}}})
			}
		},
	})
	node := protocol.NodeView{NodeID: "n1", Hostname: "box"}
	if _, err := c.LiveModels(context.Background(), node, "opencode", ""); err != nil {
		t.Fatal(err)
	}
	got, err := c.LiveModels(context.Background(), node, "opencode", "one")
	if err != nil || calls != 1 || len(got.Harnesses) != 1 || len(got.Harnesses[0].Models) != 1 || got.Harnesses[0].Models[0] != "a/one" {
		t.Fatalf("cached filtered live list: %+v calls=%d %v", got, calls, err)
	}
	if _, err := c.LiveModels(context.Background(), protocol.NodeView{NodeID: "n2", Hostname: "away"}, "opencode", ""); err == nil {
		t.Fatal("an offline machine answered")
	}
}

// A killed or empty live answer is unknown: the last good list for that
// machine and harness is served instead.
func TestLiveModelsFallsBackToLastGoodList(t *testing.T) {
	calls := 0
	mode := "good"
	_, c := openTestCoordinator(t, CoordDeps{
		NodeConn: func(string) NodeCall {
			return func(context.Context, string, any) (json.RawMessage, error) {
				calls++
				switch mode {
				case "killed":
					return json.Marshal(protocol.ModelListResult{Harnesses: []protocol.HarnessModels{
						{Name: "opencode", Error: "opencode models: signal: killed"}}})
				case "empty":
					return json.Marshal(protocol.ModelListResult{Harnesses: []protocol.HarnessModels{{Name: "opencode"}}})
				}
				return json.Marshal(protocol.ModelListResult{Harnesses: []protocol.HarnessModels{
					{Name: "opencode", Models: []string{"opencode-go/deepseek-v4.1-flash"}}}})
			}
		},
	})
	node := protocol.NodeView{NodeID: "n1", Hostname: "box"}
	first, err := c.LiveModels(context.Background(), node, "opencode", "")
	if err != nil || len(first.Harnesses) != 1 || len(first.Harnesses[0].Models) != 1 {
		t.Fatalf("first live list: %+v, %v", first, err)
	}
	for _, m := range []string{"killed", "empty"} {
		c.modelMu.Lock()
		e := c.modelCache["n1\x00opencode"]
		e.at = time.Now().Add(-2 * liveModelTTL)
		c.modelCache["n1\x00opencode"] = e
		c.modelMu.Unlock()
		mode = m
		got, err := c.LiveModels(context.Background(), node, "opencode", "")
		if err != nil || len(got.Harnesses) != 1 || len(got.Harnesses[0].Models) != 1 ||
			got.Harnesses[0].Models[0] != "opencode-go/deepseek-v4.1-flash" || got.Harnesses[0].Error != "" {
			t.Fatalf("mode %s did not serve the last good list: %+v, %v", m, got, err)
		}
	}
	if calls != 3 {
		t.Fatalf("machine read %d times, want 3", calls)
	}
}

// A profile add whose live list is unknown accepts the profile's exact id
// unchecked instead of failing the change.
func TestProfileAddAcceptsExactIDWhenLiveListUnknown(t *testing.T) {
	for _, m := range []string{"killed", "empty"} {
		t.Run(m, func(t *testing.T) {
			nodes := []protocol.NodeView{{NodeID: "n1", Hostname: "box", Online: true,
				Harnesses: []protocol.HarnessInfo{{Name: "opencode", SignedIn: "yes"}}}}
			_, c := openTestCoordinator(t, CoordDeps{
				AgentStored: func(string) (protocol.AgentView, bool, error) {
					return protocol.AgentView{NodeID: "n1"}, true, nil
				},
				Nodes:          func() ([]protocol.NodeView, error) { return nodes, nil },
				NodesWithState: func() ([]protocol.NodeView, error) { return nodes, nil },
				NodeOnline:     func(string) bool { return true },
				NodeConn: func(string) NodeCall {
					return func(context.Context, string, any) (json.RawMessage, error) {
						if m == "killed" {
							return json.Marshal(protocol.ModelListResult{Harnesses: []protocol.HarnessModels{
								{Name: "opencode", Error: "opencode models: signal: killed"}}})
						}
						return json.Marshal(protocol.ModelListResult{Harnesses: []protocol.HarnessModels{{Name: "opencode"}}})
					}
				},
				ModelUsage:      func(string, string, time.Duration) (map[string]int, error) { return nil, nil },
				FailedModels:    func(string, string) (map[string]time.Time, error) { return nil, nil },
				SucceededModels: func(string, string) (map[string]time.Time, error) { return nil, nil },
			})
			const model = "opencode-go/deepseek-v4.1-flash"
			frame := protocol.WorkerProfileFrame{WorkerProfileRequest: protocol.WorkerProfileRequest{
				Name: "deepseek", Harness: "opencode", Model: model}, Requester: "s1"}
			got, err := c.ProfileAction(context.Background(), "n1", "worker.profile.add", frame)
			if err != nil {
				t.Fatalf("profile add failed: %v", err)
			}
			if profile, ok := got.(protocol.WorkerProfile); !ok || profile.Model != model {
				t.Fatalf("profile = %+v", got)
			}
		})
	}
}

// A profile add that read a good live list before uses it when a later read is
// killed or empty, even after the five minute cache has expired.
func TestProfileAddFallsBackToCachedLiveList(t *testing.T) {
	const model = "opencode-go/deepseek-v4.1-flash"
	mode := "good"
	nodes := []protocol.NodeView{{NodeID: "n1", Hostname: "box", Online: true,
		Harnesses: []protocol.HarnessInfo{{Name: "opencode", SignedIn: "yes"}}}}
	_, c := openTestCoordinator(t, CoordDeps{
		AgentStored: func(string) (protocol.AgentView, bool, error) {
			return protocol.AgentView{NodeID: "n1"}, true, nil
		},
		Nodes:          func() ([]protocol.NodeView, error) { return nodes, nil },
		NodesWithState: func() ([]protocol.NodeView, error) { return nodes, nil },
		NodeOnline:     func(string) bool { return true },
		NodeConn: func(string) NodeCall {
			return func(context.Context, string, any) (json.RawMessage, error) {
				switch mode {
				case "killed":
					return json.Marshal(protocol.ModelListResult{Harnesses: []protocol.HarnessModels{
						{Name: "opencode", Error: "opencode models: signal: killed"}}})
				case "empty":
					return json.Marshal(protocol.ModelListResult{Harnesses: []protocol.HarnessModels{{Name: "opencode"}}})
				}
				return json.Marshal(protocol.ModelListResult{Harnesses: []protocol.HarnessModels{
					{Name: "opencode", Models: []string{model}}}})
			}
		},
		ModelUsage:      func(string, string, time.Duration) (map[string]int, error) { return nil, nil },
		FailedModels:    func(string, string) (map[string]time.Time, error) { return nil, nil },
		SucceededModels: func(string, string) (map[string]time.Time, error) { return nil, nil },
	})
	if _, err := c.LiveModels(context.Background(), nodes[0], "opencode", ""); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"killed", "empty"} {
		c.modelMu.Lock()
		e := c.modelCache["n1\x00opencode"]
		e.at = time.Now().Add(-2 * liveModelTTL)
		c.modelCache["n1\x00opencode"] = e
		c.modelMu.Unlock()
		mode = m
		frame := protocol.WorkerProfileFrame{WorkerProfileRequest: protocol.WorkerProfileRequest{
			Name: "deepseek", Harness: "opencode", Model: model}, Requester: "s1"}
		got, err := c.ProfileAction(context.Background(), "n1", "worker.profile.add", frame)
		if err != nil || got.(protocol.WorkerProfile).Model != model {
			t.Fatalf("profile add with %s read: %+v, %v", m, got, err)
		}
	}
}
