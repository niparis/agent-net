package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"

	"github.com/niparis/agent-net/internal/protocol"
)

// Part A: the main table. Its columns, its stable order and its filters.

// ---- columns ----

func TestTaskCellUsesAnnouncementThenTitleThenNothing(t *testing.T) {
	plain := agent("s_0000000000000010", "n_mac", "Mac", "claude", "web", nil)
	plain.Title = "Fix the checkout"
	if got := taskText(plain); got != "Fix the checkout" {
		t.Errorf("title fallback = %q", got)
	}
	plain.Profile.Task = "add the coupon field"
	if got := taskText(plain); got != "add the coupon field" {
		t.Errorf("announced task = %q", got)
	}
	plain.Profile.Task = ""
	plain.Title = "web"
	if got := taskText(plain); got != "" {
		t.Errorf("a title equal to the name must show nothing, got %q", got)
	}
}

// A worker's name is its automatic name, "<project> worker <n>". Its task, the
// first line its owner gave it, is the TASK cell. A harness title is only a
// fallback for TASK when there is no task.
func TestWorkerRowShowsItsNameAndItsTask(t *testing.T) {
	w := agent("s_0000000000000011", "n_mac", "Mac", "opencode", "tenebrae worker 1", func(a *protocol.AgentView) {
		a.Worker = &protocol.WorkerInfo{ID: "w_c641d30bf14ec9d6", Owner: "s_0000000000000001", Task: "deploy the routes"}
		a.Title = "tenebrae deploy"
	})
	if got := rowName(w); got != "tenebrae worker 1" {
		t.Errorf("worker row name = %q", got)
	}
	if got := taskText(w); got != "deploy the routes" {
		t.Errorf("worker task = %q", got)
	}
	// The name a plugin reports never replaces the automatic name.
	w.Profile.Name = "opencode worker tenebrae"
	if got := rowName(w); got != "opencode worker tenebrae" {
		t.Errorf("the profile name must win, got %q", got)
	}
	w.Profile.Name = "tenebrae worker 1"
	// Without a task the harness title is the fallback.
	w.Worker.Task = ""
	if got := taskText(w); got != "tenebrae deploy" {
		t.Errorf("a worker without a task should fall back to its title, got %q", got)
	}
	// With neither, the cell is blank.
	w.Title = ""
	if got := taskText(w); got != "" {
		t.Errorf("empty worker task = %q", got)
	}
	// A row with no name says which worker it is, by its worker ID.
	w.Profile.Name = ""
	w.Worker.Task = "deploy the routes"
	if got := rowName(w); got != "worker opencode w_c641d30b" {
		t.Errorf("worker fallback = %q", got)
	}
}

func TestWorkerDetailShowsItsWorkerID(t *testing.T) {
	m := newModel(120, 40)
	for i := range m.snap.Agents {
		if m.snap.Agents[i].SessionID == "s_0000000000000002" {
			m.snap.Agents[i].Worker = &protocol.WorkerInfo{ID: "w_c641d30bf14ec9d6", Owner: "s_0000000000000001", Project: "strategies"}
		}
	}
	m.selected = "s_0000000000000002"
	v := detailText(m)
	if !strings.Contains(v, "w_c641d30bf14ec9d6") {
		t.Fatalf("the detail pane lacks the worker ID:\n%s", v)
	}
}

// A worker's detail pane says how full its context window is and how many
// tokens it has used. The numbers are not there for a session that is not a
// worker, or before the harness has reported them.
func TestWorkerDetailShowsContextAndTokens(t *testing.T) {
	m := newModel(120, 40)
	for i := range m.snap.Agents {
		if m.snap.Agents[i].SessionID == "s_0000000000000002" {
			m.snap.Agents[i].Worker = &protocol.WorkerInfo{ID: "w_c641d30bf14ec9d6", Owner: "s_0000000000000001",
				Project: "strategies", ContextTokens: 84000, ContextLimit: 1000000, Tokens: 345000}
		}
	}
	m.selected = "s_0000000000000002"
	if v := detailText(m); !strings.Contains(v, "context  84k / 1M (8%)  tokens 345k") {
		t.Fatalf("the detail pane lacks the context line:\n%s", v)
	}
	// Without a context window only the token total is there.
	for i := range m.snap.Agents {
		if m.snap.Agents[i].SessionID == "s_0000000000000002" {
			m.snap.Agents[i].Worker.ContextTokens, m.snap.Agents[i].Worker.ContextLimit = 0, 0
		}
	}
	if v := detailText(m); !strings.Contains(v, "tokens   345k") || strings.Contains(v, "context  ") {
		t.Fatalf("the detail pane without a context window:\n%s", v)
	}
}

func TestModelIsAlwaysAColumn(t *testing.T) {
	for _, avail := range []int{46, 60, 80, 120} {
		found := false
		for _, c := range columns(avail, 12) {
			found = found || c.name == "MODEL"
		}
		if !found {
			t.Errorf("%d columns: MODEL is gone", avail)
		}
	}
}

func TestTableShowsTheNewColumnsAndNotTheMovedOnes(t *testing.T) {
	m := newModel(120, 34)
	out := m.testView()
	for _, want := range []string{"NAME", "MACHINE", "PROJECT", "MODEL", "STATUS", "CPU", "RAM", "TASK"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing column %q", want)
		}
	}
	for _, gone := range []string{" BRANCH ", " MODE ", " PROC ", " FUNCTION"} {
		if strings.Contains(out, gone) {
			t.Errorf("the table still has %q:\n%s", gone, out)
		}
	}
	// They are in the detail pane instead.
	m.selected = "s_0000000000000002"
	v := detailText(m)
	for _, want := range []string{"branch   feature/risk-model", "model    claude-sonnet-5-5 · background (claude --bg)"} {
		if !strings.Contains(v, want) {
			t.Errorf("the detail pane lacks %q:\n%s", want, v)
		}
	}
}

// ---- order ----

func TestSessionsAreOrderedByActivityAndStay(t *testing.T) {
	snap := fakeSnapshot()
	snap.Agents = nil
	at := t0.Add(-time.Hour)
	add := func(id, name string, seen time.Duration) {
		snap.Agents = append(snap.Agents, agent(id, "n_mac", "Mac", "claude", name, func(a *protocol.AgentView) {
			a.FirstSeen, a.LastSeen = at.Add(seen).Unix(), t0.Unix()
		}))
	}
	// Listed out of order on purpose.
	add("s_00000000000000a3", "third", 30*time.Minute)
	add("s_00000000000000a1", "first", 10*time.Minute)
	add("s_00000000000000a2", "second", 20*time.Minute)
	m := treeModel(120, 34, snap)
	if got := strings.Join(names(m), ","); got != "first,second,third" {
		t.Fatalf("order %s", got)
	}
	// Entering the busy band moves the session to its top.
	for i := range snap.Agents {
		if snap.Agents[i].Profile.Name == "third" {
			snap.Agents[i].LastSeen = t0.Add(-time.Minute).Unix()
			snap.Agents[i].Status = "busy"
		}
	}
	m = refresh(m, &fakeSource{snap: snap, events: fakeEvents()})
	if got := strings.Join(names(m), ","); got != "third,first,second" {
		t.Fatalf("order after activity %s", got)
	}
}

func TestSessionsGroupsDoNotDependOnMachineOrder(t *testing.T) {
	m := treeModel(120, 34, fakeSnapshot())
	m.groupedSessions = true
	for _, g := range m.groups() {
		if g.host != "Working" && g.host != "Idle" {
			t.Fatalf("group %s", g.host)
		}
	}
}

func TestNewSessionAppearsAtTopOfItsBand(t *testing.T) {
	m := newModel(120, 34)
	src := &fakeSource{snap: fakeSnapshot(), events: fakeEvents()}
	src.snap.Agents = append(src.snap.Agents, agent("s_00000000000000f1", "n_mac", "Mac", "pi", "just-started", func(a *protocol.AgentView) {
		a.FirstSeen, a.LastSeen = t0.Unix(), t0.Unix()
	}))
	m = refresh(m, src)
	m = quietFixtures(m)
	// The busy session stays first; the new idle session leads its band.
	m.activeOnly = false
	var mac []string
	for _, a := range m.visible() {
		mac = append(mac, a.Profile.Name)
	}
	if strings.Join(mac, ",") != "tenebrae-53,just-started,strategies,web,ci-runner,scratch" {
		t.Fatalf("Mac group %v", mac)
	}
}

// ---- filters ----

func TestActiveOnlyHidesQuietIdleSessions(t *testing.T) {
	snap := fakeSnapshot()
	for i := range snap.Agents {
		if snap.Agents[i].Profile.Name == "web" {
			snap.Agents[i].Status = "idle"
			snap.Agents[i].LastSeen = t0.Add(-25 * time.Hour).Unix()
			snap.Agents[i].LastActive = t0.Add(-25 * time.Hour).Unix()
		}
	}
	src := &fakeSource{snap: snap, events: fakeEvents(), usage: fakeUsage(), counts: fakeCounts()}
	m := New(src)
	m.loc, m.now = time.UTC, func() time.Time { return t0 }
	m = send(m, tea.WindowSizeMsg{Width: 120, Height: 34})
	m.groupedSessions = true
	m = settle(refresh(m, src))
	if !m.idleLong(snap.Agents[2]) {
		t.Fatal("web is not quiet by the rule")
	}
	if strings.Contains(strings.Join(names(m), ","), "web") {
		t.Fatal("the default active view kept a session quiet for a day")
	}
	m = keys(m, "v")
	if !strings.Contains(strings.Join(names(m), ","), "web") {
		t.Fatalf("all did not show the quiet session: %v", names(m))
	}
	v := m.testView()
	if !strings.Contains(v, "view: all") {
		t.Fatalf("the header does not show the view:\n%s", v)
	}
	if !strings.Contains(v, "Idle (") {
		t.Fatalf("the machine heading does not list all sessions:\n%s", v)
	}
	m = keys(m, "v")
	v = m.testView()
	if !strings.Contains(v, "view: active") {
		t.Fatalf("the header does not show the view:\n%s", v)
	}
	if !strings.Contains(v, "more idle · v to show") {
		t.Fatalf("the machine heading does not say what is hidden:\n%s", v)
	}
	// It does not hide busy sessions, however old their last report.
	for i := range snap.Agents {
		if snap.Agents[i].Profile.Name == "tenebrae-53" {
			snap.Agents[i].LastSeen = t0.Add(-3 * time.Hour).Unix()
		}
	}
	m = refresh(m, src)
	if !strings.Contains(strings.Join(names(m), ","), "tenebrae-53") {
		t.Fatal("a busy session was hidden as quiet")
	}
}

func TestActiveFilterCombinesWithTheTextFilterInTheHeader(t *testing.T) {
	m := keys(newModel(120, 34), "/", "t", "e", "enter")
	v := m.testView()
	if !strings.Contains(v, "view: active") || !strings.Contains(v, "filter: /te") {
		t.Fatalf("the view and the text filter are not listed together:\n%s", v)
	}
}

func TestIdleSessionsAreDim(t *testing.T) {
	snap := fakeSnapshot()
	for i := range snap.Agents {
		if snap.Agents[i].Profile.Name == "web" {
			snap.Agents[i].LastSeen = t0.Add(-2 * time.Hour).Unix()
		}
	}
	src := &fakeSource{snap: snap, events: fakeEvents(), usage: fakeUsage(), counts: fakeCounts()}
	m := New(src)
	m.activeOnly = false
	m.loc, m.now = time.UTC, func() time.Time { return t0 }
	m = send(m, tea.WindowSizeMsg{Width: 120, Height: 34})
	m = settle(refresh(m, src))
	setTestColorProfile(termenv.ANSI)
	defer setTestColorProfile(termenv.Ascii)
	for _, l := range lines(m.testView()) {
		if strings.Contains(l, "web") {
			if !strings.Contains(l, "\x1b[36m") {
				t.Fatalf("the quiet session is not dim: %q", l)
			}
			return
		}
	}
	t.Fatal("no web row")
}

func TestProjectSourceReadsAsWords(t *testing.T) {
	m := newModel(120, 40)
	m.selected = "s_0000000000000001" // tenebrae: a project both registered and seen
	v := detailText(m)
	if !strings.Contains(v, "source   seen in a session and registered") {
		t.Fatalf("the project source does not read as words:\n%s", v)
	}
}

// ---- layout ----

func TestListUsesItsHeightWithoutAGapBeforeTheDetail(t *testing.T) {
	m := newModel(120, 50)
	l := m.layout()
	if l.sessions < len(m.tableRows()) {
		t.Fatalf("table has only %d rows", l.sessions)
	}
}

func TestSessionsTableAt80ShowsAgentProjectAndTask(t *testing.T) {
	m := newModel(80, 24)
	table := ansi.Strip(strings.Join(m.sessionsTable(80, 12), "\n"))
	header := strings.Split(table, "\n")[0]
	for _, want := range []string{"NAME", "MACHINE", "PROJECT", "MODEL", "STATUS", "CPU", "RAM", "TASK"} {
		if !strings.Contains(header, want) {
			t.Errorf("80 column header is missing %q: %q", want, header)
		}
	}
	for _, gone := range []string{"TRUST", "RULE", "DLG", "DELEGATE"} {
		if strings.Contains(header, gone) {
			t.Errorf("80 column header still has %q: %q", gone, header)
		}
	}
	for _, want := range []string{"tenebrae-53", "claude", "tenebrae", "busy"} {
		if !strings.Contains(table, want) {
			t.Errorf("80 column table is missing %q:\n%s", want, table)
		}
	}
	for _, line := range strings.Split(table, "\n") {
		if ansi.StringWidth(line) > 80 {
			t.Errorf("line is %d wide: %q", ansi.StringWidth(line), line)
		}
	}
	wide := ansi.Strip(strings.Join(m.sessionsTable(120, 12), "\n"))
	if !strings.Contains(strings.Split(wide, "\n")[0], "MODEL") {
		t.Error("the 120 column header lost MODEL")
	}
}

// The gateway adds a note to a task that names an ended worker. The TASK cell
// shows it after the announced task.
func TestTaskCellShowsTheGatewayNoteAfterTheTask(t *testing.T) {
	a := agent("s_0000000000000012", "n_mac", "Mac", "claude", "web", nil)
	a.Profile.Task = "T2b worker running"
	a.Profile.TaskNote = "(worker s_0123456789abcdef ended Nov 9 01:07 UTC)"
	if got := taskText(a); got != "T2b worker running (worker s_0123456789abcdef ended Nov 9 01:07 UTC)" {
		t.Errorf("task cell = %q", got)
	}
}
