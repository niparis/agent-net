package gateway

import (
	"reflect"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// unavailableNode is a new machine whose OpenCode lists only its free models,
// as one with no provider login does.
func unavailableNode() (*protocol.NodeView, []protocol.WorkerProfile) {
	n := &protocol.NodeView{NodeID: "n-new", Hostname: "newmac", Harnesses: []protocol.HarnessInfo{{
		Name: "opencode", SignedIn: "yes", Models: []string{"opencode/free-one"},
	}}}
	profiles := []protocol.WorkerProfile{
		{Name: "deepseek alibaba", Harness: "opencode", Model: "alibaba-token-plan/deepseek-v4.1-flash-1017"},
		{Name: "free one", Harness: "opencode", Model: "opencode/free-one"},
	}
	return n, profiles
}

// bothProviders lets both profiles' providers run workers.
var bothProviders = protocol.WorkerProviders{Providers: []string{"opencode", "alibaba-token-plan"}}

func candidateNames(c []protocol.WorkerModelCandidate) []string {
	var out []string
	for _, x := range c {
		out = append(out, x.Name)
	}
	return out
}

func TestCandidatesLeaveOutModelsTheMachineDoesNotList(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	g := &Gateway{store: s}
	n, profiles := unavailableNode()
	roster := newNotStartedRoster()
	candidates, skipped, _, err := g.workerModelCandidatesWith(&candidateFacts{}, roster, n, profiles, bothProviders, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := candidateNames(candidates); !reflect.DeepEqual(got, []string{"free one"}) {
		t.Fatalf("candidates = %v, want only the listed model", got)
	}
	want := "left out, not available on newmac: deepseek alibaba"
	if !reflect.DeepEqual(skipped, []string{want}) {
		t.Fatalf("notes = %q, want %q", skipped, want)
	}
	if !strings.Contains(roster.format(), "deepseek alibaba") || !strings.Contains(roster.format(), "left out, not available on newmac") {
		t.Fatalf("roster = %q", roster.format())
	}
}

func TestCandidatesLeaveOutAModelThatFailedAtLaunchUntilTheNextInventory(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	g := &Gateway{store: s}
	n, profiles := unavailableNode()
	n.Harnesses[0].Models = append(n.Harnesses[0].Models, "alibaba-token-plan/deepseek-v4.1-flash-1017")
	s.markModelUnavailable(n.NodeID, "opencode", "alibaba-token-plan/deepseek-v4.1-flash-1017:high", "Model unavailable: alibaba-token-plan/deepseek-v4.1-flash-1017")
	candidates, _, _, err := g.workerModelCandidates(n, profiles, bothProviders, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := candidateNames(candidates); !reflect.DeepEqual(got, []string{"free one"}) {
		t.Fatalf("candidates after the mark = %v", got)
	}
	s.clearModelsUnavailable(n.NodeID)
	candidates, _, _, err = g.workerModelCandidates(n, profiles, bothProviders, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := candidateNames(candidates); len(got) != 2 {
		t.Fatalf("candidates after a new inventory = %v, want both", got)
	}
}
