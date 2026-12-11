package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/niparis/agent-net/internal/protocol"
)

// The Sessions table shows at a glance whether a session has a terminal: a
// "◐" before the name means it runs in the background. A foreground session,
// or one whose harness does not report its mode, gets no mark.

func sessionRow(t *testing.T, table, name string) string {
	t.Helper()
	for _, line := range lines(table) {
		if strings.Contains(line, name) {
			return line
		}
	}
	t.Fatalf("no row for %q in:\n%s", name, table)
	return ""
}

func TestSessionsMarkBackgroundRuns(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		m := newModel(size[0], size[1])
		m.activeOnly = false
		table := ansi.Strip(strings.Join(m.sessionsTable(size[0], 12), "\n"))
		for _, tc := range []struct {
			name string
			want bool
		}{
			{"tenebrae-53", false}, // claude in a terminal
			{"strategies", true},   // claude --bg
			{"web", false},         // opencode does not report its mode
			{"ci-runner", true},    // pi, no terminal
		} {
			row := sessionRow(t, table, tc.name)
			if got := strings.Contains(row, "◐"); got != tc.want {
				t.Errorf("%d columns, %s: marked %v, want %v in %q", size[0], tc.name, got, tc.want, row)
			}
		}
	}
}

func TestBackgroundMarkerKeepsTheTreeGlyphs(t *testing.T) {
	m := treeModel(120, 34, treeFixture())
	table := ansi.Strip(strings.Join(m.sessionsTable(120, 20), "\n"))
	if !strings.Contains(table, "├─ ⚙ backtest-a") || !strings.Contains(table, "└─ ⚙ backtest-on-a-remo") {
		t.Fatalf("the worker tree glyphs changed:\n%s", table)
	}
	// A worker gets the worker mark, never the background mark.
	if line := sessionRow(t, table, "backtest-a"); !strings.Contains(line, "⚙ backtest-a") || strings.Contains(line, "◐") {
		t.Errorf("a nested worker lacks its worker mark or is marked twice: %q", line)
	}
	// Its caller is a plain background session, so it does carry the mark.
	if line := sessionRow(t, table, "strategies"); !strings.Contains(line, "◐ strategies") {
		t.Errorf("the background caller is not marked: %q", line)
	}
}

// The worker mark works the same for every harness, and a lasting session
// never borrows it.
func TestWorkersShowTheWorkerMarkForEveryHarness(t *testing.T) {
	for _, harness := range []string{"claude", "codex", "opencode", "pi", "agy"} {
		a := protocol.AgentView{Harness: harness, Mode: protocol.ModeBackground, Worker: &protocol.WorkerInfo{ID: "w_1"}}
		if got := modeMark(a); got != "⚙ " {
			t.Errorf("%s worker mark %q, want the worker glyph", harness, got)
		}
		a.Worker = nil
		if got := modeMark(a); got != "◐ " {
			t.Errorf("%s lasting background session mark %q, want the background mark", harness, got)
		}
		a.Mode = protocol.ModeForeground
		if got := modeMark(a); got != "" {
			t.Errorf("%s lasting foreground session mark %q, want none", harness, got)
		}
	}
}

func TestWorkerMarkIsOneCell(t *testing.T) {
	if got := ansi.StringWidth(modeMark(protocol.AgentView{Worker: &protocol.WorkerInfo{ID: "w_1"}})); got != 2 {
		t.Fatalf("the worker mark is %d cells wide with its space, want 2", got)
	}
}

// An agy session in agent-net's herdr is marked like any other lasting
// background session, and one a person has open gets no mark.
func TestAgySessionsUseTheHerdrModeMark(t *testing.T) {
	m := newModel(120, 34)
	for i := range m.snap.Agents {
		if m.snap.Agents[i].SessionID == "s_0000000000000002" {
			m.snap.Agents[i].Harness, m.snap.Agents[i].Mode = "agy", protocol.ModeBackground
		}
	}
	table := ansi.Strip(strings.Join(m.sessionsTable(120, 20), "\n"))
	if row := sessionRow(t, table, "strategies"); !strings.Contains(row, "◐ strategies") {
		t.Errorf("a background agy session is not marked: %q", row)
	}
	for i := range m.snap.Agents {
		if m.snap.Agents[i].SessionID == "s_0000000000000002" {
			m.snap.Agents[i].Mode = protocol.ModeForeground
		}
	}
	table = ansi.Strip(strings.Join(m.sessionsTable(120, 20), "\n"))
	if row := sessionRow(t, table, "strategies"); strings.Contains(row, "◐") {
		t.Errorf("a foreground agy session is marked: %q", row)
	}
}

func TestDetailSaysHowTheSessionRuns(t *testing.T) {
	m := newModel(120, 34)
	for _, tc := range []struct {
		id, want string
	}{
		{"s_0000000000000001", "model    claude-opus-5-5 · terminal"},
		{"s_0000000000000002", "model    claude-sonnet-5-5 · background (claude --bg)"},
		{"s_0000000000000004", "background (pi, no terminal)"},
	} {
		m.selected = tc.id
		if v := detailText(m); !strings.Contains(v, tc.want) {
			t.Errorf("%s: detail lacks %q:\n%s", tc.id, tc.want, v)
		}
	}
	// OpenCode never reports the mode: say nothing rather than guess.
	m.selected = "s_0000000000000003"
	if v := detailText(m); strings.Contains(v, " · background") || strings.Contains(v, " · terminal") {
		t.Errorf("an unknown mode got a run suffix:\n%s", v)
	}
}

func TestRunSuffixKeepsTheModelNameNarrow(t *testing.T) {
	m := newModel(120, 34)
	_, lines := m.detailLeft(fakeAgents()[1], 40, 20)
	v := ansi.Strip(strings.Join(lines, "\n"))
	if !strings.Contains(v, "claude-sonnet-5-5") {
		t.Errorf("the clipped model row lost the model name:\n%s", v)
	}
	if strings.Contains(v, "(claude --bg)") {
		t.Errorf("the run suffix was not clipped:\n%s", v)
	}
}

func TestDetailAt80KeepsTheMessagesRow(t *testing.T) {
	v := ansi.Strip(keys(newModel(80, 24), "d").testView())
	if !strings.Contains(v, "messages 14:04") {
		t.Fatalf("the 80x24 detail pane lost the messages row:\n%s", v)
	}
}

func TestWorkerDetailSaysItRunsInTheBackground(t *testing.T) {
	m, _ := workerModel(120, 34)
	m = selectID(m, workerID)
	if v := detailText(m); !strings.Contains(v, "model    anthropic/claude-haiku-4-5 · background (worker)") {
		t.Fatalf("the worker detail lacks its run mode:\n%s", v)
	}
}

func TestHelpExplainsTheSessionMarks(t *testing.T) {
	v := keys(newModel(120, 40), "?").testView()
	for _, want := range []string{"◐", "runs in the background", "no terminal", "⚙", "worker"} {
		if !strings.Contains(v, want) {
			t.Errorf("the help screen lacks %q:\n%s", want, v)
		}
	}
}
