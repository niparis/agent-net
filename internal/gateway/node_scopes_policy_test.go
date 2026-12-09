package gateway

import (
	"strings"
	"sync/atomic"
	"testing"

	delegated "github.com/niparis/agent-net/internal/authority"
	"github.com/niparis/agent-net/internal/protocol"
)

// A scope write changes what a session may do, so the daemons must drop the
// policy they cached, or a removed scope would keep allowing for seconds.
func TestScopeWriteTellsDaemonsToDropCaches(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	var n atomic.Int32
	s.charterHook = func() { n.Add(1) }
	if _, err := s.SetScope(scopeSet("demo", protocol.ScopeMerge, "repo:demo", ""), "owner", true); err != nil {
		t.Fatal(err)
	}
	if n.Load() != 0 {
		t.Fatalf("a validation run notified %d times", n.Load())
	}
	if _, err := s.SetScope(scopeSet("demo", protocol.ScopeMerge, "repo:demo", ""), "owner", false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RemoveScope(scopeSet("demo", protocol.ScopeMerge, "repo:demo", ""), "owner", false); err != nil {
		t.Fatal(err)
	}
	if n.Load() != 2 {
		t.Fatalf("set and remove notified %d times, want 2", n.Load())
	}
	if _, err := s.RemoveScope(scopeSet("demo", protocol.ScopeMerge, "repo:demo", ""), "owner", false); err == nil {
		t.Fatal("removing a missing scope succeeded")
	}
	if n.Load() != 2 {
		t.Fatalf("a refused write notified: %d", n.Load())
	}
}

// policy.get carries the scopes of the session's role node and the delegated
// authority text built from them. A session with no scope gets neither.
func TestPolicyGetCarriesScopesAndDelegatedText(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	if _, err := r.s.db.Exec(`INSERT OR REPLACE INTO gateway_state(key,value,updated_at) VALUES('graph_ref_gate','1',0)`); err != nil {
		t.Fatal(err)
	}
	if err := r.s.loadGraphRefs(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.Exec(`INSERT INTO charter_values VALUES('agent','demo','purpose','Agent goal',1,'owner')`); err != nil {
		t.Fatal(err)
	}
	policy := func() protocol.PolicyGot {
		t.Helper()
		got, err := deliveryCall[protocol.PolicyGot](r, r.a, "policy.get", protocol.PolicyGet{SessionID: r.caller})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	got := policy()
	if len(got.Scopes) != 0 || got.Charter != "" {
		t.Fatalf("a session with no scope: scopes %v, charter %q", got.Scopes, got.Charter)
	}
	for _, kind := range []string{protocol.ScopeMerge, protocol.ScopeRelease} {
		if _, err := r.s.SetScope(scopeSet("demo", kind, "repo:demo", ""), "owner", false); err != nil {
			t.Fatal(err)
		}
	}
	got = policy()
	if len(got.Scopes) != 2 || got.Scopes[0].Kind != protocol.ScopeMerge || got.Scopes[0].Over != "repo:demo" {
		t.Fatalf("scopes = %v", got.Scopes)
	}
	// The daemon joins this text before the notes line; a trailing newline
	// would show as a blank line in the session's turn text.
	if strings.HasSuffix(got.Charter, "\n") {
		t.Fatalf("charter ends in a newline: %q", got.Charter)
	}
	if !strings.Contains(got.Charter, "Delegated authority: you may merge and release in demo.") || strings.Contains(got.Charter, "Agent goal") {
		t.Fatalf("charter = %q", got.Charter)
	}
}

// A team scope reaches the repos of the team, and an agent scope the repos the
// agent owns, so the daemon can match a folder without a graph read.
func TestScopeReposResolveTeamAndAgentAreas(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	teamWrite(t, s, protocol.TeamWrite{Action: "create", ID: "alpha", Name: "Alpha"})
	teamWrite(t, s, protocol.TeamWrite{Action: "membership", ID: "alpha", Member: &protocol.GraphRef{Kind: "repo", ID: "demo"}})
	for _, over := range []string{"team:alpha", "agent:other"} {
		if _, err := s.SetScope(scopeSet("demo", protocol.ScopeMerge, over, ""), "owner", false); err != nil {
			t.Fatal(err)
		}
	}
	scopes, repos, err := s.ScopesWithRepos("demo")
	if err != nil {
		t.Fatal(err)
	}
	if len(scopes) != 2 {
		t.Fatalf("scopes = %v", scopes)
	}
	if got := strings.Join(repos["team:alpha"], ","); got != "demo" {
		t.Fatalf("team repos = %q", got)
	}
	if got := strings.Join(repos["agent:other"], ","); got != "other" {
		t.Fatalf("agent repos = %q", got)
	}
}

// The gateway refuses the CTO's own lifecycle calls that the one owner-only
// list names, and no others.
func TestCTOLifecycleRefusalReadsTheNeverList(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	refused := delegated.LifecycleActions()
	if len(refused) == 0 {
		t.Fatal("the list names no lifecycle action")
	}
	for _, action := range refused {
		err := s.GraphLifecycle(action, protocol.GraphLifecycleRequest{}, "cto", true)
		if err == nil || !strings.Contains(err.Error(), "owner approval required") {
			t.Errorf("%s from the CTO: %v", action, err)
		}
	}
	err := s.GraphLifecycle("repo.create", protocol.GraphLifecycleRequest{}, "cto", true)
	if err != nil && strings.Contains(err.Error(), "owner approval required") {
		t.Errorf("repo.create refused: %v", err)
	}
}
