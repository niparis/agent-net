package gateway

import (
	"reflect"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestWorkerProfileAvailability(t *testing.T) {
	t.Parallel()
	available := true
	profiles := []protocol.WorkerProfile{
		{Name: "terra pi", Harness: "pi", Model: "openai-codex/gpt-6.1-terra"},
		{Name: "offline", Harness: "codex", Model: "gpt-6.1-sol"},
		{Name: "works", Harness: "opencode", Model: "fake/m1"},
	}
	nodes := []protocol.NodeView{
		{NodeID: "n_pi", Hostname: "pi-host", Online: true, Harnesses: []protocol.HarnessInfo{{Name: "pi", Models: []string{"openai/gpt-6.1-terra", "openai/gpt-6.1-sol", "openai/gpt-6.1-luna", "openai/gpt-6.1"}}}},
		{NodeID: "n_codex", Hostname: "offline-host", Online: false, Harnesses: []protocol.HarnessInfo{{Name: "codex", Models: []string{"gpt-6.1-sol"}}}},
		{NodeID: "n_oc", Hostname: "oc-host", Online: true, Harnesses: []protocol.HarnessInfo{{Name: "opencode", Models: []string{"fake/m1"}}}},
	}
	got := withWorkerProfileAvailability(profiles, nodes, nil)
	if len(got) != 3 {
		t.Fatalf("profiles: %+v", got)
	}
	if got[0].Available == nil || !*got[0].Available || len(got[0].MachineAvailability) != 1 || got[0].MachineAvailability[0].ResolvedModel != "openai/gpt-6.1-terra" {
		t.Errorf("provider prefix should resolve: %+v", got[0])
	}
	if len(got[0].MachinesChecked) != 1 || got[0].MachinesChecked[0] != "pi-host" {
		t.Errorf("profile machine checks: %+v", got[0])
	}
	if got[1].Available == nil || *got[1].Available || len(got[1].MachinesChecked) != 1 || got[1].MachinesChecked[0] != "offline-host" {
		t.Errorf("offline-only harness should be known but unavailable: %+v", got[1])
	}
	if got[2].Available == nil || *got[2].Available != available || len(got[2].Closest) != 0 || got[2].MachinesChecked[0] != "oc-host" {
		t.Errorf("available profile: %+v", got[2])
	}
}

func TestWorkerProfileAvailabilityResolvesAcrossProviders(t *testing.T) {
	t.Parallel()
	profiles := []protocol.WorkerProfile{
		{Name: "terra pi", Harness: "pi", Model: "openai-codex/gpt-6.1-terra"},
		{Name: "other", Harness: "pi", Model: "other/x"},
	}
	nodes := []protocol.NodeView{
		{NodeID: "n_mac", Hostname: "mac", Online: true, Harnesses: []protocol.HarnessInfo{{Name: "pi", Models: []string{"openai-codex/gpt-6.1-terra"}}}},
		{NodeID: "n_research", Hostname: "research", Online: true, Harnesses: []protocol.HarnessInfo{{Name: "pi", Models: []string{"openai/gpt-6.1-terra"}}}},
		{NodeID: "n_ambiguous", Hostname: "ambiguous", Online: true, Harnesses: []protocol.HarnessInfo{{Name: "pi", Models: []string{"openai/x", "azure/x"}}}},
	}

	got := withWorkerProfileAvailability(profiles, nodes, nil)
	if got[0].Available == nil || !*got[0].Available || len(got[0].MachineAvailability) != 3 {
		t.Fatalf("profile should resolve on both provider variants: %+v", got[0])
	}
	if got[0].MachineAvailability[0].Machine != "ambiguous" || !got[0].MachineAvailability[0].Available ||
		got[0].MachineAvailability[1].Machine != "mac" || !got[0].MachineAvailability[1].Available ||
		got[0].MachineAvailability[2].Machine != "research" || !got[0].MachineAvailability[2].Available ||
		got[0].MachineAvailability[2].ResolvedModel != "openai/gpt-6.1-terra" {
		t.Fatalf("per-machine provider resolution: %+v", got[0].MachineAvailability)
	}
	if got[1].Available == nil || !*got[1].Available || len(got[1].MachineAvailability) != 3 {
		t.Fatalf("availability comes from the machine, not a stored model list: %+v", got[1])
	}
	var ambiguous []string
	for _, machine := range got[1].MachineAvailability {
		if machine.Machine == "ambiguous" {
			ambiguous = machine.Ambiguous
		}
	}
	if !reflect.DeepEqual(ambiguous, []string{"azure/x", "openai/x"}) {
		t.Fatalf("ambiguous providers not reported: %v", ambiguous)
	}
}

func TestWorkerProfileRoster(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	p := protocol.WorkerProfile{Name: "opencode fake/m1", Harness: "opencode", Model: "fake/m1", AddedBy: "s_test", AddedAt: 123}
	if err := s.AddWorkerProfile(p, "owner"); err != nil {
		t.Fatal(err)
	}
	profiles, err := s.WorkerProfiles()
	if err != nil || len(profiles) != 1 || !reflect.DeepEqual(profiles[0], p) {
		t.Fatalf("list %+v %v", profiles, err)
	}
	replacement := p
	replacement.Model = "fake/m2"
	if err := s.AddWorkerProfile(replacement, "owner"); err != nil {
		t.Fatalf("replace: %v", err)
	}
	profiles, err = s.WorkerProfiles()
	if err != nil || len(profiles) != 1 || profiles[0].Model != "fake/m2" {
		t.Fatalf("after replacement %+v %v", profiles, err)
	}
	if err := s.RemoveWorkerProfile(p.Name, "owner"); err != nil {
		t.Fatal(err)
	}
	profiles, err = s.WorkerProfiles()
	if err != nil || len(profiles) != 0 {
		t.Fatalf("after removal %+v %v", profiles, err)
	}
}

func TestWorkerProfileAvailabilityFromConfigAndHistory(t *testing.T) {
	t.Parallel()
	profiles := []protocol.WorkerProfile{
		{Name: "configured", Harness: "opencode", Model: "m", Machines: []string{"build"}},
		{Name: "history", Harness: "opencode", Model: "m"},
	}
	nodes := []protocol.NodeView{
		{NodeID: "n_build", Hostname: "build", Online: true, Harnesses: []protocol.HarnessInfo{{Name: "opencode"}}},
		{NodeID: "n_other", Hostname: "other", Online: true, Harnesses: []protocol.HarnessInfo{{Name: "opencode"}}},
		{NodeID: "n_old", Hostname: "old", Online: false, Harnesses: []protocol.HarnessInfo{{Name: "opencode"}}},
	}
	history := map[string]map[string]bool{"history": {"n_old": true}}
	got := withWorkerProfileAvailability(profiles, nodes, nil, history)
	if len(got[0].MachinesChecked) != 1 || got[0].MachinesChecked[0] != "build" || got[0].Available == nil || !*got[0].Available {
		t.Fatalf("configured machine: %+v", got[0])
	}
	if len(got[1].MachinesChecked) != 3 || got[1].Available == nil || !*got[1].Available {
		t.Fatalf("history machine: %+v", got[1])
	}
	seen := map[string]bool{}
	for _, m := range got[1].MachineAvailability {
		seen[m.Machine] = m.Available
	}
	if !seen["other"] || seen["old"] {
		t.Fatalf("per-machine availability: %+v", got[1].MachineAvailability)
	}
}

func TestWorkerProfileAvailabilitySignedOut(t *testing.T) {
	t.Parallel()
	profiles := []protocol.WorkerProfile{{Name: "sol", Harness: "codex", Model: "gpt-6.1-sol"}}
	nodes := []protocol.NodeView{{Hostname: "host", Online: true, Harnesses: []protocol.HarnessInfo{{Name: "codex", SignedIn: "no", Models: []string{"gpt-6.1-sol"}}}}}
	got := withWorkerProfileAvailability(profiles, nodes, nil)[0]
	if got.Available == nil || *got.Available || len(got.MachineAvailability) != 1 || got.MachineAvailability[0].Available {
		t.Fatalf("signed-out profile: %+v", got)
	}
}

// saveWorkerProfiles replaces the stored roster. Tests seed rosters with it;
// the product edits the roster through editWorkerProfiles.
func (s *Store) saveWorkerProfiles(profiles []protocol.WorkerProfile) error {
	return s.editWorkerProfiles("owner", func([]protocol.WorkerProfile) ([]protocol.WorkerProfile, error) {
		return profiles, nil
	})
}
