package gateway

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// The Graph carries the same place the turn text builds (decision 0205): the
// Repo, its lead and whom the lead reports to.
func TestGraphNodePlaceMatchesTurnText(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	agent, err := r.s.GraphForRefWithPlaces(&protocol.GraphRef{Kind: "agent", ID: "other"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if plain, err := r.s.GraphForRef(&protocol.GraphRef{Kind: "agent", ID: "other"}); err != nil {
		t.Fatal(err)
	} else if got := graphNodeByRef(t, plain, protocol.GraphRef{Kind: "agent", ID: "other"}); got.Place != nil {
		t.Fatal("a graph read without Places paid for place data")
	}
	lead := graphNodeByRef(t, agent, protocol.GraphRef{Kind: "agent", ID: "other"})
	if lead.Place == nil || lead.Place.ReportsTo != "the CTO" {
		t.Fatalf("agent place: %+v", lead.Place)
	}

	repo, err := r.s.GraphForRefWithPlaces(&protocol.GraphRef{Kind: "repo", ID: "demo"}, true)
	if err != nil {
		t.Fatal(err)
	}
	member := graphNodeByRef(t, repo, protocol.GraphRef{Kind: "repo", ID: "demo"})
	if member.Place == nil {
		t.Fatal("repo node has no place")
	}
	p := *member.Place
	if p.Repo != "demo" || p.RepoLead != "forge-lead" || p.ReportsTo != "the repo lead forge-lead" {
		t.Fatalf("repo place: %+v", p)
	}
	text, err := r.s.placeText(r.member)
	if err != nil || !strings.Contains(text, "Your lead: forge-lead.") {
		t.Fatalf("turn text and card disagree: %q %v", text, err)
	}
}

func graphNodeByRef(t *testing.T, g protocol.Graph, ref protocol.GraphRef) protocol.Node {
	t.Helper()
	for _, n := range g.Nodes {
		if n.Ref != nil && *n.Ref == ref {
			return n
		}
	}
	t.Fatalf("no node %+v in %+v", ref, g.Nodes)
	return protocol.Node{}
}
