package gateway

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// The agents and projects screens read the lead of a Repo through its topic.
// A lead write must move both topics, or a screen keeps the old lead.
func TestRepoLeadWriteRefreshesTheAgentsAndProjectsTopics(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	before := s.topicVersions()
	if _, err := s.db.Exec(`UPDATE sessions SET agent_id='other' WHERE repo_id='demo'`); err != nil {
		t.Fatal(err)
	}
	other := protocol.GraphRef{Kind: "agent", ID: "other"}
	if err := s.SetLead(protocol.LeadSetRequest{Ref: protocol.GraphRef{Kind: "repo", ID: "demo"}, Lead: &other}, "owner", false); err != nil {
		t.Fatal(err)
	}
	after := s.topicVersions()
	if after[protocol.TopicAgents] == before[protocol.TopicAgents] {
		t.Fatal("the agents topic did not move on a repo lead write")
	}
	if after[protocol.TopicProjects] == before[protocol.TopicProjects] {
		t.Fatal("the projects topic did not move on a repo lead write")
	}
}
