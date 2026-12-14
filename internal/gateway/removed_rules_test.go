package gateway

import (
	"github.com/niparis/agent-net/internal/protocol"
	"testing"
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
