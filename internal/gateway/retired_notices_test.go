package gateway

import (
	"github.com/niparis/agent-net/internal/protocol"
	"strings"
	"testing"
	"time"
)

func TestDeliveredRequestKeepsWaitWithoutNotice(t *testing.T) {
	s, c := newTestStore(t)
	a, b := twoSessions(t, s)
	setWait(t, s, b, &protocol.Waiting{Kind: protocol.WaitingQuestion, Text: "Review?", Since: c.t.Unix()})
	_, notice, noticed := deliver(t, s, a, b, "no-wait-notice")
	if noticed || notice.ID != "" {
		t.Fatalf("unexpected notice: %+v", notice)
	}
	got, _, err := s.Agent(b)
	if err != nil || got.Waiting == nil {
		t.Fatalf("wait lost: %+v, %v", got.Waiting, err)
	}
}

func TestBlockedAnnounceStoresTaskWithoutNotice(t *testing.T) {
	s, _, member, _ := leadMemberRig(t)
	announce(t, s, member, protocol.ProfileAnnounce{Task: deniedMerge})
	var count int
	if err := s.db.QueryRow(`SELECT count(*) FROM messages WHERE idem_key LIKE 'member_blocked:%'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("unexpected blocked notices: %d", count)
	}
	got, _, err := s.Agent(member)
	if err != nil || got.Profile.Task != deniedMerge {
		t.Fatalf("task lost: %+v, %v", got.Profile, err)
	}
}

func TestRequestPromptStampColumnsRemoved(t *testing.T) {
	s, _ := newTestStore(t)
	for _, table := range []string{"sessions", "messages"} {
		var count int
		if err := s.db.QueryRow(`SELECT count(*) FROM pragma_table_info(?) WHERE name IN ('owner_prompt','owner_prompt_at')`, table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("%s still has prompt stamp columns", table)
		}
	}
}

func TestLeadTickHasOnlyItsOwnChanges(t *testing.T) {
	s, c, member, lead := loopLeadRig(t)
	announce(t, s, member, protocol.ProfileAnnounce{Task: deniedMerge})
	memberWorker(t, s, member, "ch_unused", c.t)
	idleSince(t, s, c, lead, time.Minute)
	result := runLoops(t, s, c)
	messages := loopMessages(t, s)
	if len(result) != 1 || result[0].Outcome != protocol.LoopSent || len(messages) != 1 {
		t.Fatalf("tick: %+v messages: %+v", result, messages)
	}
	if strings.Contains(messages[0].Body, "Members:") {
		t.Fatalf("retired report: %s", messages[0].Body)
	}
}

func TestEndedWorkerTaskStaysAsAnnounced(t *testing.T) {
	s, c, member, _ := leadMemberRig(t)
	ended := memberWorker(t, s, member, "", c.t)
	task := "Review worker " + ended
	announce(t, s, member, protocol.ProfileAnnounce{Task: task})
	got, ok, err := s.Agent(member)
	if err != nil || !ok {
		t.Fatalf("agent: %v %v", ok, err)
	}
	if row := sessionRow(got, false, s.now(), func(id string) string { return id }); row.Task != task {
		t.Fatalf("task: %q", row.Task)
	}
}
