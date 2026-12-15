package gateway

import (
	"reflect"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// The Agents list resolves every row's charter in memory. It must match a
// single EffectiveCharter call for the same row.
func TestAgentListChartersMatchEffectiveCharter(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	for _, q := range []protocol.CharterSetRequest{
		{Level: "repo", Node: "demo", Attr: "purpose", Value: "Demo purpose"},
		{Level: "agent", Node: "demo", Attr: "purpose", Value: "Handles fixes"},
	} {
		if err := s.SetLevelCharter(q, "owner", false); err != nil {
			t.Fatal(err)
		}
	}
	// Pin the demo session's Agent so its own charter applies.
	if _, err := s.db.Exec(`UPDATE sessions SET agent_id='demo' WHERE repo_id='demo'`); err != nil {
		t.Fatal(err)
	}
	agents, err := s.Agents(protocol.QueryAgents{})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, a := range agents {
		project := projectOfSession(a)
		want, err := s.EffectiveCharter(project, a.AgentID)
		if err != nil {
			t.Fatalf("%s: %v", a.SessionID, err)
		}
		if a.Charter.Effective == nil {
			t.Fatalf("%s: no effective charter", a.SessionID)
		}
		if !reflect.DeepEqual(*a.Charter.Effective, want) {
			t.Fatalf("%s (%q): batch %+v, single %+v", a.SessionID, project, *a.Charter.Effective, want)
		}
		seen[project] = true
	}
	if !seen["demo"] || !seen["other"] {
		t.Fatalf("fixture projects missing: %v", seen)
	}
	demo, err := s.EffectiveCharter("demo", "demo")
	if err != nil {
		t.Fatal(err)
	}
	if demo.Purpose != "Demo purpose\nHandles fixes" {
		t.Fatalf("demo charter: %+v", demo)
	}
}

// Repo and agent purposes join with a newline in EffectiveCharter, while the
// repo graph node keeps its own repo purpose.
func TestRepoAndAgentPurposeJoin(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	for _, q := range []protocol.CharterSetRequest{
		{Level: "agent", Node: "demo", Attr: "purpose", Value: "Agent text"},
		{Level: "repo", Node: "demo", Attr: "purpose", Value: "Repo text"},
	} {
		if err := s.SetLevelCharter(q, "owner", false); err != nil {
			t.Fatal(err)
		}
	}
	c, err := s.EffectiveCharter("demo", "demo")
	if err != nil {
		t.Fatal(err)
	}
	if c.Purpose != "Repo text\nAgent text" {
		t.Fatalf("effective purpose = %q, want %q", c.Purpose, "Repo text\nAgent text")
	}
	g, err := s.Graph()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range g.Nodes {
		if n.Name != "demo" {
			continue
		}
		found = true
		if n.Charter.Purpose != "Repo text" {
			t.Fatalf("graph purpose = %q", n.Charter.Purpose)
		}
		text := protocol.NodeContext(g, n.Name)
		if !strings.Contains(text, "purpose: Repo text") {
			t.Fatalf("turn text purpose = %q", text)
		}
	}
	if !found {
		t.Fatalf("graph has no demo node: %+v", g.Nodes)
	}
}
