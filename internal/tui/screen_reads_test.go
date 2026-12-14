package tui

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/niparis/agent-net/internal/protocol"
)

// readsSource keeps the set of reads each snapshot asked for, so a test can say
// what a screen reads. The fake answers with every part, as it always did.
type readsSource struct {
	*fetchCountSource
	mu    sync.Mutex
	reads []map[string]bool
}

func (r *readsSource) SnapshotWith(ctx context.Context, opts SnapshotOptions) (Snapshot, error) {
	r.mu.Lock()
	r.reads = append(r.reads, maps.Clone(opts.Methods))
	r.mu.Unlock()
	snap, err := r.fetchCountSource.SnapshotWith(ctx, opts)
	// A part that was not read keeps the copy the screen had, as the operator does.
	if opts.Methods != nil && !opts.Methods[protocol.OpWorkerProfiles] {
		snap.WorkerProfiles = opts.Previous.WorkerProfiles
	}
	return snap, err
}

// lastReads returns the reads of the latest snapshot, sorted.
func (r *readsSource) lastReads() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.reads) == 0 {
		return nil
	}
	var out []string
	for method := range r.reads[len(r.reads)-1] {
		out = append(out, method)
	}
	slices.Sort(out)
	return out
}

// readsModel is the Sessions screen after its first refresh, with the topic
// subscription active and a clock the test moves by hand.
func readsModel(t *testing.T) (Model, *readsSource, *time.Time) {
	t.Helper()
	src := &readsSource{fetchCountSource: &fetchCountSource{fakeSource: &fakeSource{snap: fakeSnapshot(), events: fakeEvents(), usage: fakeUsage(), counts: fakeCounts()}}}
	clock := t0
	m := New(src)
	m.loc, m.now = time.UTC, func() time.Time { return clock }
	m = send(m, tea.WindowSizeMsg{Width: 120, Height: 34})
	m = refresh(m, src)
	m.topicActive = true
	m.topicDirty = map[string]bool{}
	src.resetCalls()
	return m, src, &clock
}

// The sessions list with the detail pane closed reads the agents and the
// machines that it shows. Projects stay: the feed prints a project's display
// name, and the feed is on this screen.
func TestIdleSessionsReadsOnlyWhatItShows(t *testing.T) {
	m, src, clock := readsModel(t)
	*clock = clock.Add(topicRefreshGap)
	m.topicDirty[protocol.TopicAgents] = true
	if !m.topicRefreshDue() {
		t.Fatal("a changed agents topic did not wake the sessions screen")
	}
	m = send(m, m.fetchCmd()())
	want := []string{protocol.OpAgents, protocol.OpNodes, protocol.OpProjects}
	if got := src.lastReads(); !slices.Equal(got, sortedStrings(want)) {
		t.Fatalf("idle sessions read %v, want %v", got, sortedStrings(want))
	}
}

// Each screen reads what it shows and nothing else. The table covers the tabs
// and the parts that open inside a tab.
func TestEachScreenReadsWhatItShows(t *testing.T) {
	base := []string{protocol.OpAgents, protocol.OpNodes, protocol.OpProjects}
	quotas := []string{protocol.OpAgents, protocol.OpNodes, protocol.OpWorkerProfiles, protocol.OpWorkerProvidersGet,
		protocol.OpProtectedProvidersGet, protocol.OpWorkerFloorsGet, protocol.OpScoresGet}
	settings := []string{protocol.OpAgents, protocol.OpNodes, protocol.OpTimeZoneGet, "notification_settings"}
	tests := []struct {
		name  string
		setup func(m *Model)
		want  []string
	}{
		{"sessions with the detail pane open", func(m *Model) { m.expand = true }, append(base, protocol.OpGraphGet)},
		{"sessions with a selected cell", func(m *Model) { m.sessionCell = 1 }, append(base, protocol.OpGraphGet)},
		{"sessions with help open", func(m *Model) { m.help = true }, append(base, protocol.OpGraphGet)},
		{"graph tab", func(m *Model) { m.tab = graphTab }, base},
		{"messages tab", func(m *Model) { m.tab, m.focus = messagesTab, focusFeed }, base},
		{"quotas tab", func(m *Model) { m.tab = quotasTab }, quotas},
		{"quotas workers log", func(m *Model) { m.tab, m.workersLog = quotasTab, true }, append(quotas, protocol.OpWorkerLog)},
		{"settings tab", func(m *Model) { m.tab = settingsTab }, settings},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m, src, _ := readsModel(t)
			tc.setup(&m)
			m = send(m, m.fetchCmd()())
			if got := src.lastReads(); !slices.Equal(got, sortedStrings(tc.want)) {
				t.Fatalf("read %v, want %v", got, sortedStrings(tc.want))
			}
		})
	}
}

// A change to a topic that no visible part reads does not wake the screen.
func TestDirtyWorkersDoesNotWakeIdleSessions(t *testing.T) {
	m, _, clock := readsModel(t)
	*clock = clock.Add(10 * time.Second) // less than the safety refresh
	m.topicDirty[protocol.TopicWorkers] = true
	if m.topicRefreshDue() {
		t.Fatal("a workers change woke the idle sessions screen")
	}
	m.topicDirty[protocol.TopicAgents] = true
	if !m.topicRefreshDue() {
		t.Fatal("an agents change did not wake the idle sessions screen")
	}
}

// Opening the detail pane is a change of view: the next refresh reads what the
// pane shows, without waiting for a topic to move.
func TestOpeningTheDetailPaneLoadsItsReads(t *testing.T) {
	m, src, _ := readsModel(t)
	m, _ = press(m, keyRunes("d"))
	if !m.expand {
		t.Fatal("d did not open the detail pane")
	}
	if !m.topicRefreshDue() {
		t.Fatal("opening the detail pane did not ask for a refresh")
	}
	m = send(m, m.fetchCmd()())
	if got := src.lastReads(); !slices.Contains(got, protocol.OpGraphGet) {
		t.Fatalf("the detail pane read %v, want the graph too", got)
	}
}

// The hidden items are read at startup, on each safety refresh (30 seconds)
// and on R. Changes to the agents in between do not read them.
func TestHiddenItemsAreReadAtStartupEvery30sAndOnRefresh(t *testing.T) {
	src := &readsSource{fetchCountSource: &fetchCountSource{fakeSource: &fakeSource{snap: fakeSnapshot(), events: fakeEvents(), usage: fakeUsage(), counts: fakeCounts()}}}
	clock := t0
	m := New(src)
	m.loc, m.now = time.UTC, func() time.Time { return clock }
	m = send(m, tea.WindowSizeMsg{Width: 120, Height: 34})
	m = refresh(m, src)
	if got := src.count("hidden_get"); got != 1 {
		t.Fatalf("startup read hidden items %d times, want 1", got)
	}
	m.topicActive = true
	m.topicDirty = map[string]bool{}
	for second := 1; second < 30; second++ {
		clock = t0.Add(time.Duration(second) * time.Second)
		m.topicDirty[protocol.TopicAgents] = true
		if m.topicRefreshDue() {
			m = send(m, m.fetchCmd()())
		}
	}
	if got := src.count("hidden_get"); got != 1 {
		t.Fatalf("agents changes read hidden items %d times in 29 seconds, want 1", got)
	}
	clock = t0.Add(30 * time.Second)
	m.topicDirty[protocol.TopicAgents] = true
	if !m.topicRefreshDue() {
		t.Fatal("the 30 second safety refresh did not come due")
	}
	m = send(m, m.fetchCmd()())
	if got := src.count("hidden_get"); got != 2 {
		t.Fatalf("hidden items read %d times after 30 seconds, want 2", got)
	}
	clock = t0.Add(40 * time.Second)
	m, cmd := press(m, keyRunes("R"))
	if cmd == nil {
		t.Fatal("R did not start a refresh")
	}
	m = send(m, cmd())
	if got := src.count("hidden_get"); got != 3 {
		t.Fatalf("R read hidden items %d times in total, want 3", got)
	}
}

// Messages read the body's first line only on the Messages tab.
func TestSnippetsAreReadOnlyOnTheMessagesTab(t *testing.T) {
	m, _ := feedModel(fakeEvents(), map[string]protocol.Message{})
	for _, it := range m.feed.items {
		it.Snip = snipNone
	}
	if cmd := m.wantSnippets(); cmd != nil {
		t.Fatal("the sessions tab asked for message bodies")
	}
	m.tab = messagesTab
	if cmd := m.wantSnippets(); cmd == nil {
		t.Fatal("the messages tab did not ask for a message body")
	}
}

// The top processes of a session are read only while its detail pane is open.
func TestTopProcessesAreNotReadWithTheDetailPaneClosed(t *testing.T) {
	m := newModel(100, 30)
	m.top = map[string]*topEntry{}
	if m.wantTop() != nil {
		t.Fatal("top processes were read with the detail pane closed")
	}
	m.expand = true
	if m.wantTop() == nil {
		t.Fatal("top processes were not read with the detail pane open")
	}
}

// The CTO's name is read again after five minutes, and the refresh key reads
// it at once.
func TestCTONameIsReadEveryFiveMinutesAndOnRefresh(t *testing.T) {
	src := &ctoNameFake{fakeSource: &fakeSource{snap: fakeSnapshot(), events: fakeEvents()}, title: "Atlas"}
	clock := t0
	m := New(src)
	m.loc, m.now = time.UTC, func() time.Time { return clock }
	m = send(m, tea.WindowSizeMsg{Width: 120, Height: 34})
	m = refresh(m, src)
	read := func() bool {
		cmd := m.ctoNameTick()
		if cmd == nil {
			return false
		}
		m = send(m, cmd())
		return true
	}
	if !read() {
		t.Fatal("the first tick did not read the CTO's name")
	}
	clock = t0.Add(5*time.Minute - time.Second)
	if read() {
		t.Fatal("the CTO's name was read again before five minutes")
	}
	clock = t0.Add(5 * time.Minute)
	if !read() {
		t.Fatal("the CTO's name was not read after five minutes")
	}
	clock = clock.Add(10 * time.Second)
	m, _ = press(m, keyRunes("R"))
	if !read() {
		t.Fatal("R did not read the CTO's name")
	}
}

func sortedStrings(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return out
}

// The sessions header warns about a quota that a worker profile can start,
// even when no agent runs there. The profiles are read at startup, so the
// warning shows on the first sessions screen, and the last value is kept.
func TestSessionsHeaderWarnsForAProfileOnlyProviderFromStartup(t *testing.T) {
	snap := fakeSnapshot()
	// Only a claude session runs; the codex quota is known from the profile alone.
	snap.Agents = snap.Agents[:1]
	snap.WorkerProfiles = []protocol.WorkerProfile{{Name: "codex worker", Harness: "codex", Model: "gpt-5-codex"}}
	usage := fakeUsage()
	usage.Local.Quotas = &protocol.Quotas{GeneratedAt: t0.Unix(), Providers: []protocol.QuotaProvider{
		{Provider: "codex", Plan: "pro", Windows: []protocol.QuotaWindow{{ID: "week", PercentUsed: 90}}},
	}}
	src := &readsSource{fetchCountSource: &fetchCountSource{fakeSource: &fakeSource{snap: snap, events: fakeEvents(), usage: usage, counts: fakeCounts()}}}
	m := New(src)
	m.loc, m.now = time.UTC, func() time.Time { return t0 }
	m = send(m, tea.WindowSizeMsg{Width: 120, Height: 34})
	m = refresh(m, src)
	if warning, _ := m.quotaWarning(); !strings.Contains(warning, "codex 90%") {
		t.Fatalf("startup sessions header warning = %q, want the codex quota", warning)
	}
	m = refresh(m, src)
	if warning, _ := m.quotaWarning(); !strings.Contains(warning, "codex 90%") {
		t.Fatalf("a later sessions refresh lost the profile: warning = %q", warning)
	}
	if slices.Contains(src.lastReads(), protocol.OpWorkerProfiles) {
		t.Fatal("a later sessions refresh read the profiles again")
	}
	m, cmd := press(m, keyRunes("R"))
	if cmd == nil {
		t.Fatal("R did not start a refresh")
	}
	m = send(m, cmd())
	if !slices.Contains(src.lastReads(), protocol.OpWorkerProfiles) {
		t.Fatal("R did not read the profiles")
	}
}

// The first lines of the Messages tab come in one batch: one reply carries
// every visible body, so the tab settles after one round trip, not one body
// per update.
func TestMessageBodiesArriveInOneBatch(t *testing.T) {
	const a, b = "s_0000000000000001", "s_0000000000000002"
	events := []protocol.FeedEvent{
		ev(1, -3*time.Minute, "msg.stored", "m_1", a, b, "request", nil),
		ev(2, -2*time.Minute, "msg.stored", "m_2", b, a, "reply", nil),
		ev(3, -1*time.Minute, "msg.stored", "m_3", a, b, "request", nil),
	}
	m, _ := feedModel(events, map[string]protocol.Message{
		"m_1": {ID: "m_1", Body: "one"}, "m_2": {ID: "m_2", Body: "two"}, "m_3": {ID: "m_3", Body: "three"},
	})
	m.tab = messagesTab
	cmd := m.wantSnippets()
	if cmd == nil {
		t.Fatal("the Messages tab asked for no bodies")
	}
	batch, ok := cmd().(snippetsMsg)
	if !ok || len(batch.results) != 3 {
		t.Fatalf("the first reply is not one batch of the three bodies: %#v", batch)
	}
	m = send(m, batch)
	for _, id := range []string{"m_1", "m_2", "m_3"} {
		if it := m.feed.byMsg[id]; it == nil || it.Snip != snipDone {
			t.Fatalf("%s is not read after the batch", id)
		}
	}
	if m.wantSnippets() != nil {
		t.Fatal("bodies asked again after the batch")
	}
}
