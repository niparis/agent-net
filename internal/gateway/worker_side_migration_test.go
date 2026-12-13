package gateway

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// The place of the fix in the migration list after the baseline.
const agentNetWorkerSideMigrations = 14

// A gateway from before the fix stored worker_side "agent-net" on every
// message that had the system as a party. The migration clears those rows
// when no worker is the other party. When the other party is a worker, the
// row goes to that worker, as it would have on a new gateway.
func TestMigrationClearsAgentNetWorkerSide(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "gateway.db")
	// Open one migration short, as a gateway from before the fix was.
	s, err := openStoreWith(path, storeOpen{migrations: migrations[:agentNetWorkerSideMigrations-1]})
	if err != nil {
		t.Fatal(err)
	}
	node, _, err := s.CreateNode("h1", "linux")
	if err != nil {
		t.Fatal(err)
	}
	ownerID, err := s.UpsertSession(node, owner("h1"))
	if err != nil {
		t.Fatal(err)
	}
	alice, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "na", Name: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	worker, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "opencode", NativeID: "nw", Worker: &protocol.WorkerInfo{ID: "w_mig", Owner: ownerID}})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	brief := protocol.WorkerTaskBodyBriefBar("", protocol.WorkerBrief{Notes: "Task"}, "", "", "", "", "", "", "", settings.Snapshot{}, "", nil)
	insertConversationMessage(t, s, "m_brief", "c_brief", alice, "agent-net", brief, at)
	insertConversationMessage(t, s, "m_plain", "c_plain", alice, "agent-net", "a normal message", at.Add(time.Minute))
	insertConversationMessage(t, s, "m_notice", "c_notice", "agent-net", worker,
		"[agent-net worker notice]\nstatus: done\n", at.Add(2*time.Minute))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = OpenStore(path)
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	defer s.Close()
	want := map[string]string{"m_brief": "", "m_plain": "", "m_notice": worker}
	for id, side := range want {
		var got string
		if err := s.db.QueryRow(`SELECT worker_side FROM messages WHERE id=?`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != side {
			t.Errorf("worker_side of %s = %q, want %q", id, got, side)
		}
	}
}
