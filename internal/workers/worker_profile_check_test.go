package workers

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func profileListDeps(s *Store, nodes []protocol.NodeView, lists map[string][]string) CoordDeps {
	return withCallerRule(CoordDeps{
		Now: s.now,
		AgentStored: func(string) (protocol.AgentView, bool, error) {
			return protocol.AgentView{NodeID: "n_mbp"}, true, nil
		},
		Nodes:          func() ([]protocol.NodeView, error) { return nodes, nil },
		NodesWithState: func() ([]protocol.NodeView, error) { return nodes, nil },
		NodeOnline:     func(string) bool { return true },
		NodeConn: func(nodeID string) NodeCall {
			return func(context.Context, string, any) (json.RawMessage, error) {
				return json.Marshal(protocol.ModelListResult{Harnesses: []protocol.HarnessModels{{Name: "opencode", Models: lists[nodeID]}}})
			}
		},
		ModelUsage:      func(string, string, time.Duration) (map[string]int, error) { return nil, nil },
		FailedModels:    func(string, string) (map[string]time.Time, error) { return nil, nil },
		SucceededModels: func(string, string) (map[string]time.Time, error) { return nil, nil },
	})
}

func availableOn(profile protocol.WorkerProfile) []string {
	var out []string
	for _, machine := range profile.MachineAvailability {
		if machine.Available {
			out = append(out, machine.Machine)
		}
	}
	return out
}

// A profile that one machine can run is saved even when another machine with
// the same harness cannot run its model. available_on lists only the machine
// that passed the check.
func TestProfileAddSavesWhenOneMachineCanRunModel(t *testing.T) {
	const model = "alibaba-token-plan/deepseek-v4.1-flash-1214"
	lists := map[string][]string{
		"n_mbp": {model, "opencode-go/other"},
		"n_m2":  {"opencode-go/other"},
	}
	nodes := []protocol.NodeView{
		{NodeID: "n_mbp", Hostname: "Nicolas-MBP", Online: true, Harnesses: []protocol.HarnessInfo{{Name: "opencode", SignedIn: "yes", Models: lists["n_mbp"]}}},
		{NodeID: "n_m2", Hostname: "M2Max", Online: true, Harnesses: []protocol.HarnessInfo{{Name: "opencode", SignedIn: "yes", Models: lists["n_m2"]}}},
	}
	s := openTestStore(t, nil)
	c := NewCoordinator(s, profileListDeps(s, nodes, lists))
	t.Cleanup(c.Close)
	frame := protocol.WorkerProfileFrame{WorkerProfileRequest: protocol.WorkerProfileRequest{
		Name: "alibaba max", Harness: "opencode", Model: model, Effort: "max"}, Requester: "s1"}
	got, err := c.ProfileAction(context.Background(), "n_mbp", "worker.profile.add", frame)
	if err != nil {
		t.Fatalf("profile add on one valid machine failed: %v", err)
	}
	profile, ok := got.(protocol.WorkerProfile)
	if !ok || profile.Model != model || profile.Effort != "max" {
		t.Fatalf("profile = %+v", got)
	}
	list, err := c.ProfileAction(context.Background(), "n_mbp", "worker.profile.list", protocol.WorkerProfileFrame{Requester: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	profiles, ok := list.([]protocol.WorkerProfile)
	if !ok || len(profiles) != 1 {
		t.Fatalf("profiles = %+v", list)
	}
	if on := availableOn(profiles[0]); !reflect.DeepEqual(on, []string{"Nicolas-MBP"}) {
		t.Fatalf("available_on = %v, want [Nicolas-MBP]; availability = %+v", on, profiles[0].MachineAvailability)
	}
}

// A profile no machine can run is refused, and the error names each machine
// and why it cannot run the model.
func TestProfileAddRefusesWhenNoMachineCanRunModel(t *testing.T) {
	const model = "alibaba-token-plan/deepseek-v4.1-flash-1214"
	lists := map[string][]string{
		"n_mbp": {"alibaba-token-plan/deepseek-v4.1-flash-1017", "opencode-go/other"},
		"n_m2":  {"opencode-go/other"},
	}
	nodes := []protocol.NodeView{
		{NodeID: "n_mbp", Hostname: "Nicolas-MBP", Online: true, Harnesses: []protocol.HarnessInfo{{Name: "opencode", SignedIn: "yes", Models: lists["n_mbp"]}}},
		{NodeID: "n_m2", Hostname: "M2Max", Online: true, Harnesses: []protocol.HarnessInfo{{Name: "opencode", SignedIn: "yes", Models: lists["n_m2"]}}},
	}
	s := openTestStore(t, nil)
	c := NewCoordinator(s, profileListDeps(s, nodes, lists))
	t.Cleanup(c.Close)
	frame := protocol.WorkerProfileFrame{WorkerProfileRequest: protocol.WorkerProfileRequest{
		Name: "alibaba max", Harness: "opencode", Model: model, Effort: "max"}, Requester: "s1"}
	_, err := c.ProfileAction(context.Background(), "n_mbp", "worker.profile.add", frame)
	var rej Rejection
	if !errors.As(err, &rej) {
		t.Fatalf("error = %v, want refusal", err)
	}
	for _, want := range []string{"no model in the list matches", "Nicolas-MBP", "M2Max", "not listed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q missing %q", err.Error(), want)
		}
	}
	profiles, err := s.WorkerProfiles()
	if err != nil || len(profiles) != 0 {
		t.Fatalf("a profile was saved: %+v, %v", profiles, err)
	}
}

// available_on lists only machines whose reported models include the profile
// model, and leaves out a machine whose provider has no login there.
func TestWorkerProfileAvailabilityDropsMachineWithoutModel(t *testing.T) {
	const model = "alibaba-token-plan/deepseek-v4.1-flash-1214"
	profile := protocol.WorkerProfile{Name: "alibaba max", Harness: "opencode", Model: model, Effort: "max"}
	nodes := []protocol.NodeView{
		{NodeID: "n_mbp", Hostname: "Nicolas-MBP", Online: true, Harnesses: []protocol.HarnessInfo{{Name: "opencode", SignedIn: "yes", Models: []string{model, "opencode-go/other"}}}},
		{NodeID: "n_m2", Hostname: "M2Max", Online: true, Harnesses: []protocol.HarnessInfo{{Name: "opencode", SignedIn: "yes", Models: []string{"opencode-go/other"}}}},
	}
	got := WithWorkerProfileAvailability([]protocol.WorkerProfile{profile}, nodes, nil)[0]
	if got.Available == nil || !*got.Available {
		t.Fatalf("profile available = %+v, want true on one machine", got.Available)
	}
	if on := availableOn(got); !reflect.DeepEqual(on, []string{"Nicolas-MBP"}) {
		t.Fatalf("available_on = %v, want [Nicolas-MBP]; availability = %+v", on, got.MachineAvailability)
	}

	// The same model listed on a machine with no login for its provider is
	// also not available there.
	nodes[1].Harnesses[0].Models = []string{model, "opencode-go/other"}
	nodes[1].Harnesses[0].NoLogin = []string{"alibaba-token-plan"}
	got = WithWorkerProfileAvailability([]protocol.WorkerProfile{profile}, nodes, nil)[0]
	if on := availableOn(got); !reflect.DeepEqual(on, []string{"Nicolas-MBP"}) {
		t.Fatalf("available_on with no login = %v, want [Nicolas-MBP]; availability = %+v", on, got.MachineAvailability)
	}
}
