package tui

import (
	"context"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/niparis/agent-net/internal/protocol"
)

// countingCTOSource counts the reads of one CTO poll, so a test can say what
// an idle box costs.
type countingCTOSource struct {
	*fakeCTOSource
	settings, history, window, text int
	windowValue                     protocol.CTOGraphWindow
}

func (f *countingCTOSource) CTOSettings(ctx context.Context) (protocol.CTOSettings, error) {
	f.settings++
	return f.fakeCTOSource.CTOSettings(ctx)
}

func (f *countingCTOSource) CTOGraphHistory(ctx context.Context, after int64) ([]protocol.CTOGraphChange, error) {
	f.history++
	return f.fakeCTOSource.CTOGraphHistory(ctx, after)
}

func (f *countingCTOSource) CTOGraphWindow(context.Context, bool) (protocol.CTOGraphWindow, error) {
	f.window++
	return f.windowValue, nil
}

func (f *countingCTOSource) SessionText(ctx context.Context, q protocol.TextQuery) (protocol.TextPage, error) {
	f.text++
	return f.fakeCTOSource.SessionText(ctx, q)
}

func (f *countingCTOSource) calls() (settings, history, window, text int) {
	return f.settings, f.history, f.window, f.text
}

func openCountingCTO(t *testing.T) (Model, *countingCTOSource) {
	t.Helper()
	src := &countingCTOSource{fakeCTOSource: &fakeCTOSource{fakeSource: &fakeSource{snap: fakeSnapshot()}}}
	m := New(src)
	m.loc, m.now = time.UTC, func() time.Time { return t0 }
	m.width, m.height = 120, 34
	next, _ := m.update(tea.KeyPressMsg{Text: "C", Code: []rune("C")[0]})
	return next.(Model), src
}

// An idle CTO box reads only the timeline. The settings, the drive window and
// the graph history change on a write or a topic move, not every second.
func TestCTOIdlePollReadsOnlyTheTimeline(t *testing.T) {
	m, src := openCountingCTO(t)
	m = send(m, m.ctoPollCmd()())
	if s, h, w, x := src.calls(); s != 1 || h != 1 || w != 1 || x != 1 {
		t.Fatalf("first poll: settings=%d history=%d window=%d text=%d", s, h, w, x)
	}
	m = send(m, m.ctoPollCmd()())
	if s, h, w, x := src.calls(); s != 1 || h != 1 || w != 1 || x != 2 {
		t.Fatalf("idle poll: settings=%d history=%d window=%d text=%d", s, h, w, x)
	}
	// A graph change is the signal to read its history again, and only once.
	m.topicActive = true
	m.topicVersions = map[string]uint64{protocol.TopicGraph: 3}
	m = send(m, m.ctoPollCmd()())
	if s, h, w, x := src.calls(); s != 1 || h != 2 || w != 1 || x != 3 {
		t.Fatalf("graph move: settings=%d history=%d window=%d text=%d", s, h, w, x)
	}
	m = send(m, m.ctoPollCmd()())
	s, h, _, _ := src.calls()
	if s != 1 || h != 2 {
		t.Fatalf("same graph version: settings=%d history=%d", s, h)
	}
	t.Logf("idle CTO poll: %d settings and %d history reads in 4 polls", s, h)
}

// A write of the settings shows at once without asking again.
func TestCTOSettingsWriteKeepsTheReadCount(t *testing.T) {
	m, src := openCountingCTO(t)
	next, cmd := m.ctoKey(tea.KeyPressMsg{Text: "m", Code: []rune("m")[0]})
	m = next.(Model)
	if cmd != nil || m.cto.settingsForm == nil {
		t.Fatal("the model form did not open")
	}
	next, cmd = m.ctoKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("the form did not save")
	}
	m = send(m, cmd())
	if s, _, _, _ := src.calls(); s != 0 {
		t.Fatalf("opening and saving the form read the settings %d times", s)
	}
	m = send(m, m.ctoPollCmd()())
	if s, _, _, _ := src.calls(); s != 0 {
		t.Fatalf("the next poll read the settings again (%d)", s)
	}
}

// A slow poll keeps what the box shows and waits for the next tick instead of
// asking again at once.
func TestCTOSlowPollDoesNotRetryAtOnce(t *testing.T) {
	src := &fakeCTOSource{fakeSource: &fakeSource{snap: fakeSnapshot()}}
	src.textFn = func(protocol.TextQuery) (protocol.TextPage, error) {
		return protocol.TextPage{}, context.DeadlineExceeded
	}
	m := New(src)
	m.cto = &ctoState{polling: true, generation: 1}
	next, cmd := m.update(m.ctoPollCmd()())
	m = next.(Model)
	if cmd != nil {
		t.Fatal("a slow poll was retried at once")
	}
	if !m.cto.slow || m.cto.polling {
		t.Fatalf("slow=%t polling=%t", m.cto.slow, m.cto.polling)
	}
}

// A settings change made in another box carries no topic, so this box reads it
// again on the fallback instead of waiting to be reopened.
func TestCTOSettingsChangeElsewhereShowsWithinTheFallback(t *testing.T) {
	m, src := openCountingCTO(t)
	m = send(m, m.ctoPollCmd()())
	src.fakeCTOSource.settings = protocol.CTOSettings{Harness: "opencode", Model: "fake/m2", OpenCodeModel: "fake/m2", Title: "Night shift"}
	clock := t0.Add(ctoFallbackRead - time.Second)
	m.now = func() time.Time { return clock }
	m = send(m, m.ctoPollCmd()())
	if m.cto.title == "Night shift" {
		t.Fatal("the settings were read before the fallback was due")
	}
	clock = t0.Add(ctoFallbackRead)
	m = send(m, m.ctoPollCmd()())
	if got := m.cto.title; got != "Night shift" {
		t.Fatalf("the settings change made elsewhere showed as %q after the fallback", got)
	}
}

// The drive window opened from another box carries no topic either, so it
// reaches this box on the same fallback.
func TestCTOWindowOpenedElsewhereShowsWithinTheFallback(t *testing.T) {
	m, src := openCountingCTO(t)
	m = send(m, m.ctoPollCmd()())
	until := t0.Add(time.Hour)
	src.windowValue = protocol.CTOGraphWindow{Until: until}
	clock := t0.Add(ctoFallbackRead)
	m.now = func() time.Time { return clock }
	m = send(m, m.ctoPollCmd()())
	if !m.cto.windowUntil.Equal(until) {
		t.Fatalf("the window opened elsewhere showed as %v after the fallback", m.cto.windowUntil)
	}
}

// An idle CTO tab costs one timeline read a second and two reads of each
// slow-changing value a minute.
func TestCTOIdleTabCostPerMinute(t *testing.T) {
	m, src := openCountingCTO(t)
	clock := t0
	m.now = func() time.Time { return clock }
	m = send(m, m.ctoPollCmd()())
	src.settings, src.history, src.window, src.text = 0, 0, 0, 0
	for i := 0; i < 60; i++ {
		clock = clock.Add(time.Second)
		m = send(m, m.ctoPollCmd()())
	}
	s, h, w, x := src.calls()
	if s != 2 || h != 2 || w != 2 || x != 60 {
		t.Fatalf("idle tab per minute: settings=%d history=%d window=%d text=%d", s, h, w, x)
	}
	t.Logf("idle CTO tab calls per minute: settings=%d window=%d history=%d text=%d total=%d", s, w, h, x, s+w+h+x)
}
