package gateway

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A member that waits on its own lead is in an ordinary wait inside its Repo.
// The owner has nothing to do with it (decision 0126).

// One wait, several ticks: the lead hears of it once. A changed text is new.
func TestUnchangedWaitGivesOneNoticeOverSeveralTicks(t *testing.T) {
	t.Parallel()
	s, c, member, lead := loopLeadRig(t)
	announce(t, s, member, protocol.ProfileAnnounce{Task: "T2b worker running"})
	explicit := func(text string) {
		t.Helper()
		w := fmt.Sprintf(`{"explicit":true,"kind":"input","text":%q,"since":%d}`, text, c.t.Unix())
		if _, err := s.db.Exec(`UPDATE sessions SET waiting=? WHERE id=?`, w, member); err != nil {
			t.Fatal(err)
		}
	}
	tickBodies := func() []string {
		t.Helper()
		var out []string
		// The lead reports progress, so the loop does not pause for none.
		announce(t, s, lead, protocol.ProfileAnnounce{Task: "working on the parser"})
		for i := 0; i < 2; i++ {
			idleSince(t, s, c, lead, time.Minute)
			runLoops(t, s, c)
		}
		for _, m := range loopMessages(t, s) {
			out = append(out, m.Body)
		}
		return out
	}
	explicit("need a decision on the schema")
	bodies := tickBodies()
	if len(bodies) != 2 {
		t.Fatalf("ticks sent = %d", len(bodies))
	}
	for i, b := range bodies {
		if has := strings.Contains(b, "need a decision on the schema"); has != (i == 0) {
			t.Fatalf("tick %d: wait listed = %v\n%s", i, has, b)
		}
	}
	// The wait text changes: it is listed once more.
	explicit("need a decision on the index")
	bodies = tickBodies()
	if len(bodies) != 4 {
		t.Fatalf("ticks sent = %d", len(bodies))
	}
	for i, b := range bodies[2:] {
		if has := strings.Contains(b, "need a decision on the index"); has != (i == 0) {
			t.Fatalf("tick %d after the change: wait listed = %v\n%s", i, has, b)
		}
	}
}

// The announce notice follows the wait text, not the task line around it.
