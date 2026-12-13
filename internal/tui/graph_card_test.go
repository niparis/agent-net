package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
)

func TestNetworkTabUsesDigitOnly(t *testing.T) {
	m := mapModel(120, 34, fakeGraph())
	if len(tabNames) != 5 || !strings.Contains(ansi.Strip(m.titleLine(120)), "2 Graph 3 Quotas") || strings.Contains(ansi.Strip(m.titleLine(120)), "Desk") {
		t.Fatalf("wrong tabs: %v", tabNames)
	}
	for _, key := range []string{"2"} {
		n := keys(m, key)
		if n.tab != graphTab || n.mapOn {
			t.Fatalf("%s did not open Graph", key)
		}
	}
	for _, key := range []string{"M", "G"} {
		if n := keys(m, key); n.tab == graphTab {
			t.Fatalf("%s still opens Graph", key)
		}
	}
}
func TestGraphFindSelectsMatch(t *testing.T) {
	m := graphModel(120, 34)
	m.tab = graphTab
	m = keys(m, "/", "project-12", "enter")
	if m.mp.selected != "project-12" || m.mapOn || m.mp.finding {
		t.Fatal("graph search did not select match")
	}
}
func TestOnboardingNetworkUsesGraph(t *testing.T) {
	m, _ := onboardingModel()
	for _, step := range []string{"see", "see-machine", "talk", "cto"} {
		m.onboarding.Steps[step] = "done"
	}
	if step := m.onboardingStep(); step.id != "map" || !strings.Contains(step.label, "Graph") {
		t.Fatalf("network step: %+v", step)
	}
}

func TestGraphCardHasNoSeparateNavigationAndOpensSessions(t *testing.T) {
	m := graphModel(120, 34)
	m = keys(m, "enter")
	selected := m.mp.selected
	m = keys(m, "left", "right", "up", "down", "z")
	if m.mp.selected != selected {
		t.Fatal("card changed the network selection")
	}
	m = keys(m, "enter")
	if m.tab != 0 || m.mapOn || m.filter != selected {
		t.Fatal("card sessions did not open filtered Sessions")
	}
}

func TestGraphSearchCancelAndDisplayName(t *testing.T) {
	m := graphModel(80, 24)
	selected := m.mp.selected
	m = keys(m, "/", "nothing", "esc", "esc")
	if m.mp.selected != selected {
		t.Fatal("cancel changed selection")
	}
	m.snap.Projects = append(m.snap.Projects, protocol.ProjectView{Name: "project-12", DisplayName: "Evidence API"})
	m = keys(m, "/", "Evidence", "enter")
	if m.mp.selected != "project-12" {
		t.Fatal("display name did not match")
	}
}

func TestGraphDeliveryListsAllConfiguredSteps(t *testing.T) {
	m := graphModel(80, 24)
	lines := strings.Join(m.graphDeliveryOwners("project-02"), " ")
	for _, step := range []string{"accept", "test", "review", "merge", "release", "verify"} {
		if !strings.Contains(lines, step) {
			t.Errorf("missing %s in %q", step, lines)
		}
	}
}
