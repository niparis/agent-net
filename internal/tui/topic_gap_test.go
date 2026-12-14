package tui

import (
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A changed topic is read at once after a quiet time. While topics keep
// changing, the reads are the gap apart, and nothing is lost: the topics stay
// changed until a read gets them.
func TestChangedTopicsAreReadNoSoonerThanTheGap(t *testing.T) {
	start := time.Unix(1000, 0)
	now := start
	m := New(&fakeSource{snap: fakeSnapshot()})
	m.now = func() time.Time { return now }
	m.topicActive = true
	m.topicLastFull = start
	m.topicView = m.topicViewKey()
	m.topicDirty = map[string]bool{protocol.TopicAgents: true}
	if !m.topicRefreshDue() {
		t.Fatal("the first change after a quiet time was not read at once")
	}
	m.topicFetchedAt = start
	reads := 0
	for second := 1; second <= 20; second++ {
		now = start.Add(time.Duration(second) * time.Second)
		if m.topicRefreshDue() {
			reads++
			m.topicFetchedAt = now
			m.topicLastFull = now // a read of every part ends the safety wait too
		}
	}
	// A topic that changes in every one of 20 seconds was read before in every one.
	if reads != 6 {
		t.Fatalf("%d reads in 20 changed seconds, want one in each gap of %v", reads, topicRefreshGap)
	}
	t.Logf("20 simulated seconds of changed topics: reads before=20 after=%d", reads)
	if !m.topicDirty[protocol.TopicAgents] {
		t.Fatal("a deferred read dropped the changed topic")
	}
}
