package tui

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// fetchCountSource counts the calls the one-second refresh makes, so a test can
// say what each tab asks for.
type fetchCountSource struct {
	*fakeSource
	mu    sync.Mutex // a refresh asks its reads together
	calls map[string]int
}

func (f *fetchCountSource) Call(_ context.Context, method string, _ any) (json.RawMessage, error) {
	f.countCall(method)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch method {
	case protocol.OpFrictionFind:
		return json.Marshal(protocol.FrictionFindResult{})
	}
	return nil, nil
}

func (f *fetchCountSource) Snapshot(ctx context.Context) (Snapshot, error) {
	f.countCall("Snapshot")
	f.countCall("worker_log") // a full Snapshot always reads the worker log
	return f.fakeSource.Snapshot(ctx)
}

func (f *fetchCountSource) SnapshotWith(ctx context.Context, opts SnapshotOptions) (Snapshot, error) {
	f.countCall("Snapshot")
	if opts.WorkerLog {
		f.countCall("worker_log")
	}
	return f.fakeSource.Snapshot(ctx)
}

func (f *fetchCountSource) Events(ctx context.Context, after int64, limit int) ([]protocol.FeedEvent, error) {
	f.countCall("Events")
	return f.fakeSource.Events(ctx, after, limit)
}

func (f *fetchCountSource) HiddenItems(ctx context.Context) (protocol.HiddenItems, error) {
	f.countCall("hidden_get")
	return f.fakeSource.HiddenItems(ctx)
}

func (f *fetchCountSource) Usage(ctx context.Context) (Usage, error) {
	f.countCall("usage")
	return f.fakeSource.Usage(ctx)
}

func (f *fetchCountSource) Counts(ctx context.Context) (protocol.SessionCounts, error) {
	f.countCall("counts")
	return f.fakeSource.Counts(ctx)
}

func (f *fetchCountSource) countCall(method string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[method]++
}

func (f *fetchCountSource) resetCalls() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = map[string]int{}
}

func (f *fetchCountSource) count(method string) int { return f.calls[method] }

func refreshTimes(m Model, n int) Model {
	for i := 0; i < n; i++ {
		m = send(m, m.fetchCmd()())
	}
	return m
}

// The usage topic moves with session activity every second, but the daemons
// report usage every ten seconds. A moved topic is the signal to read again
// only when the five second interval is due.
func TestUsageTopicDoesNotBeatItsInterval(t *testing.T) {
	src := &fetchCountSource{fakeSource: &fakeSource{snap: fakeSnapshot(), usage: fakeUsage(), counts: fakeCounts()}}
	m := New(src)
	clock := t0
	m.loc, m.now = time.UTC, func() time.Time { return clock }
	m.topicActive = true
	m.topicLastFull = t0
	m.topicView = m.topicViewKey()
	m.topicDirty = map[string]bool{}
	m = refreshTimes(m, 1)
	src.resetCalls()
	for i := 0; i < 60; i++ {
		clock = clock.Add(time.Second)
		m.topicDirty[protocol.TopicUsage] = true
		m = send(m, m.fetchCmd()())
	}
	got := src.count("usage")
	if got > 14 {
		t.Fatalf("%d usage reads in a minute with a moving topic, want at most 14", got)
	}
	t.Logf("usage reads per minute with a moving usage topic: %d", got)
}

// Delivery changes feed the Sessions task column. Other tabs do not ask for
// them.
func TestDeliveryTickOnlyOnShowingScreens(t *testing.T) {
	clock := t0
	m := treeModel(80, 24, mergerFixture())
	m.deliverySrc = &fakeDelivery{}
	m.now = func() time.Time { return clock }
	clock = t0.Add(2 * deliveryRefreshEvery)
	m.tab = messagesTab
	if _, cmd := m.deliveryTick(); cmd != nil {
		t.Fatal("Messages asked for delivery changes")
	}
	m.tab = sessionsTab
	if _, cmd := m.deliveryTick(); cmd == nil {
		t.Fatal("Sessions did not ask for delivery changes")
	}
}

// The friction section is read only on the Work tab, and at most once a minute.
func TestFrictionReadOnlyOnTheWorkTab(t *testing.T) {
	src := &fetchCountSource{fakeSource: &fakeSource{snap: fakeSnapshot()}}
	clock := t0
	m := New(src)
	m.loc, m.now = time.UTC, func() time.Time { return clock }
	m.tab = sessionsTab
	m = refresh(m, src)
	if got := src.count(protocol.OpFrictionFind); got != 0 {
		t.Fatalf("the Sessions tab read friction %d times", got)
	}
	m.tab = quotasTab
	m = refresh(m, src)
	if got := src.count(protocol.OpFrictionFind); got != 1 {
		t.Fatalf("the Work tab read friction %d times", got)
	}
	m = refresh(m, src)
	if got := src.count(protocol.OpFrictionFind); got != 1 {
		t.Fatalf("a second refresh inside the minute read friction %d times", got)
	}
	clock = t0.Add(frictionRefreshEvery)
	m = refresh(m, src)
	if got := src.count(protocol.OpFrictionFind); got != 2 {
		t.Fatalf("the read did not refresh after a minute: %d", got)
	}
}

// No refresh reads tips, even on an empty network, where the old tips banner
// asked the gateway every second.
func TestFetchReadsNoTips(t *testing.T) {
	src := &fetchCountSource{fakeSource: &fakeSource{snap: Snapshot{Connected: true, NodeID: "n_mac"}, usage: fakeUsage(), counts: fakeCounts()}}
	m := New(src)
	clock := t0
	m.loc, m.now = time.UTC, func() time.Time { return clock }
	m.width, m.height = 120, 34
	m.tab = sessionsTab
	m = refreshTimes(m, 3)
	if got := src.count("onboarding_get"); got != 0 {
		t.Errorf("%d onboarding_get calls over three refreshes, want none", got)
	}
}
