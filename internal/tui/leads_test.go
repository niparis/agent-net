package tui

import (
	"fmt"
	"strings"
	"testing"
)

func TestOwnerDefaultLeadHasNoMarkOrWidthCost(t *testing.T) {
	m := quietFixtures(newModel(120, 34))
	for i := range m.snap.Agents {
		m.snap.Agents[i].RepoLead = true
		m.snap.Agents[i].RepoLeadExplicit = false
	}
	got := m.testView()
	if strings.Contains(got, "★") {
		t.Fatalf("owner-default leads should not be marked:\n%s", got)
	}
	golden(t, "leads_owner_default_120x34", got)
}

func TestLeadLimitGoldens(t *testing.T) {
	for _, size := range []struct{ w, h int }{{80, 24}, {120, 34}, {160, 40}} {
		m, base := workerModel(size.w, size.h)
		m = quietFixtures(m)
		m.src = &settingsValuesTestSource{fakeSource: base}
		for i := range m.snap.Agents {
			if m.snap.Agents[i].SessionID == "s_0000000000000002" {
				m.snap.Agents[i].RepoLead = true
				m.snap.Agents[i].RepoLeadExplicit = true
				m.snap.Agents[i].RepoAgentCount = 3
			}
			if m.snap.Agents[i].SessionID == "s_0000000000000001" {
				m.snap.Agents[i].RepoAgentCount = 4
			}
		}
		golden(t, fmt.Sprintf("leads_sessions_%dx%d", size.w, size.h), m.testView())
	}
}
