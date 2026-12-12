package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/niparis/agent-net/internal/protocol"
)

func spaceKey() tea.KeyPressMsg { return tea.KeyPressMsg{Text: " ", Code: []rune(" ")[0]} }

func TestIntegrationsFormTogglesAndSavesForTheNetwork(t *testing.T) {
	m, src := workerModel(120, 40)
	src.intg = protocol.Integrations{PolicyHook: true}
	src.intgSet = true

	m, cmd := openSessionSetting(m, 2)
	if m.mode != modeIntegrations || cmd == nil {
		t.Fatalf("the settings menu must open the form and read the answers, mode %v", m.mode)
	}
	m = send(m, cmd())
	screen := strings.Join(lines(m.testView()), "\n")
	for _, want := range []string{"Integrations (all machines)", "[x] Claude: add your node's charter to each prompt", "[ ] Claude: accept messages from your other agents"} {
		if !strings.Contains(screen, want) {
			t.Errorf("form lacks %q:\n%s", want, screen)
		}
	}

	// Turn the first row on, and the policy hook off.
	m, _ = press(m, spaceKey())
	m, _ = press(m, tea.KeyPressMsg{Code: tea.KeyDown})
	m, _ = press(m, tea.KeyPressMsg{Code: tea.KeyDown})
	m, _ = press(m, spaceKey())
	m, cmd = press(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("Enter must save")
	}
	msg := cmd()
	if _, ok := msg.(integrationsSavedMsg); !ok {
		t.Fatalf("save gave %T", msg)
	}
	m = send(m, msg)
	if m.mode != modeNormal || m.notice.err {
		t.Fatalf("mode %v notice %+v", m.mode, m.notice)
	}
	if len(src.intgSaved) != 1 {
		t.Fatalf("saved %d times", len(src.intgSaved))
	}
	got := src.intgSaved[0]
	if !got.PeerMessages || got.PolicyHook {
		t.Errorf("saved %+v", got)
	}
	if !strings.Contains(m.notice.text, "within a minute") {
		t.Errorf("notice: %q", m.notice.text)
	}
}

func TestIntegrationsFormEscCancels(t *testing.T) {
	m, src := workerModel(120, 40)
	m, cmd := openSessionSetting(m, 2)
	m = send(m, cmd())
	m, _ = press(m, spaceKey())
	m, _ = press(m, tea.KeyPressMsg{Code: tea.KeyEsc})
	if m.mode != modeNormal || len(src.intgSaved) != 0 {
		t.Fatalf("esc saved or stayed in the form: mode %v saved %d", m.mode, len(src.intgSaved))
	}
}

func TestHarnessUpdateSettingsToggle(t *testing.T) {
	m, src := workerModel(120, 40)
	m, cmd := openSessionSetting(m, 2)
	m = send(m, cmd())
	screen := strings.Join(lines(m.testView()), "\n")
	if !strings.Contains(screen, "[x] Keep harnesses updated") {
		t.Fatalf("missing default on switch: %s", screen)
	}
	for range protocol.IntegrationSpecs() {
		m, _ = press(m, tea.KeyPressMsg{Code: tea.KeyDown})
	}
	m, _ = press(m, spaceKey())
	m, cmd = press(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = send(m, cmd())
	if len(src.intgSaved) != 1 || !src.intgSaved[0].HarnessUpdatesOff {
		t.Fatalf("not saved: %+v", src.intgSaved)
	}
}

func TestHarnessUpdateGraphFailure(t *testing.T) {
	m, _ := workerModel(120, 40)
	row := machineRow{nodeID: "n", harnesses: []protocol.HarnessInfo{{Name: "pi", Update: &protocol.HarnessUpdate{Result: "failed", Detail: "no network"}}}}
	if got := m.machineHarnessNote(row, []machineRow{row}); !strings.Contains(got, "pi update failed: no network") {
		t.Fatalf("note: %q", got)
	}
}
