package tui

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A project's display name shows wherever the project is named: the Sessions
// list, the message feed and the session filter.
func TestProjectDisplayInSessionsAndMessages(t *testing.T) {
	m, _ := workerModel(120, 34)
	m.snap.Projects = append(m.snap.Projects, protocol.ProjectView{Name: "cogforge", DisplayName: "Evidence API"})
	a := &m.snap.Agents[0]
	a.Repo.Project = "cogforge"
	a.ProjectDisplayName = "Evidence API"
	if !strings.Contains(m.testView(), "Evidence API") {
		t.Fatalf("sessions: %s", m.testView())
	}
	a.Profile.Name = "cogforge"
	if got := m.conversationName(a.SessionID); got != "Evidence API" {
		t.Fatalf("message name %q", got)
	}
	m.filter = "Evidence API"
	if !matches(*a, m.filter) {
		t.Fatal("display name did not match session filter")
	}
}
