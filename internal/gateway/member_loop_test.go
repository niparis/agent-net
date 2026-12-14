package gateway

import (
	"fmt"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// memberWorker adds a worker that the member started, a finished run for it,
// and (when change is set) an open delivery change that came from it.
func memberWorker(t *testing.T, s *Store, member, change string, endedAt time.Time) string {
	t.Helper()
	node, err := s.SessionNode(member)
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "codex", NativeID: "w-" + change, Worker: &protocol.WorkerInfo{ID: "w_" + change, Owner: member}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE sessions SET online=0,status='ended',worker_run_active=0,last_seen=? WHERE id=?`, endedAt.UnixNano(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO worker_runs(node_id,session_id,harness,outcome,ended_at,caller_session_id) VALUES(?,?,?,?,?,?)`,
		node, id, "codex", "done", endedAt.Unix(), member); err != nil {
		t.Fatal(err)
	}
	if change != "" {
		if _, err := s.db.Exec(`INSERT INTO delivery_changes(id,project,machine,branch,head_commit,revision,origin,title,state,created_at,updated_at)
			VALUES(?,?,?,?,?,1,?,?,'open',0,0)`, change, "demo", node, "agent-net/"+change, "abc",
			fmt.Sprintf(`{"kind":"worker","session_id":%q}`, id), "Title"); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

// loopLeadRig puts a 4h loop on the lead's node and starts its clock. The
// member is the session of repo demo.
func loopLeadRig(t *testing.T) (s *Store, c *clock, member, lead string) {
	t.Helper()
	s, c, member, lead = leadMemberRig(t)
	loopNode(t, s, c, lead)
	loopTicks(t, s)
	return s, c, member, lead
}
