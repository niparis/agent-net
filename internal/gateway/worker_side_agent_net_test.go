package gateway

import (
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// agent-net is the reserved system sender and has no session record. A worker
// brief sent to it must not make it a worker: before the fix the trigger set
// worker_side to "agent-net", and the conversation list showed a worker thread
// for the system that loaded all of its messages.
func TestWorkerBriefToAgentNetIsNotAWorkerThread(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	_, alice, _ := conversationFixture(t, s)
	brief := protocol.WorkerTaskBodyBriefBar("", protocol.WorkerBrief{Notes: "Task"}, "", "", "", "", "", "", "", settings.Snapshot{}, "", nil)
	insertConversationMessage(t, s, "m_brief", "c_brief", alice, "agent-net", brief, time.Now())

	var side string
	if err := s.db.QueryRow(`SELECT worker_side FROM messages WHERE id='m_brief'`).Scan(&side); err != nil {
		t.Fatal(err)
	}
	if side != "" {
		t.Fatalf("worker_side = %q, want empty: agent-net is not a worker", side)
	}
	page, err := s.ConversationsPage(protocol.QueryConversations{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range page.Conversations {
		if c.ID == "worker:agent-net" {
			t.Fatalf("conversation list has a worker thread for agent-net: %+v", c)
		}
	}
}
