package gateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func handbackNoticeFixture(t *testing.T, combined bool) (*deliveryRig, protocol.Change, protocol.Message, []string, time.Duration) {
	t.Helper()
	r := newDeliveryRig(t)
	if _, err := r.s.db.Exec(`INSERT INTO projects(node_id,path,name,added_at,checked_at,graph_excluded) VALUES(?,'/code/demo','demo',0,0,2)`, r.a); err != nil {
		t.Fatal(err)
	}
	if err := r.s.AddNode("reviewer", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetDeliveryOwner(protocol.DeliveryOwnerSetRequest{Project: "demo", Step: "review", Node: "reviewer"}, "owner"); err != nil {
		t.Fatal(err)
	}

	q := r.workerSubmit("feature/compact", commitA)
	q.WithWorkerNotice = combined
	q.DiffStat = "main.go | 2 +-\n1 file changed, 1 insertion(+), 1 deletion(-)"
	q.Done = []string{"The login works."}
	began := time.Now()
	c := r.submit(r.a, q).Change.Change
	if !combined {
		r.g.dispatchStepTasks(context.Background())
	}
	notice := protocol.FormatWorkerNotice(protocol.WorkerNotice{Status: "done", Session: r.worker, Harness: "claude", Model: "fake:high", Project: "demo", Host: "fixture", Worktree: "/tmp/fixture/worktree", Branch: q.Branch, Head: commitA, Change: c.ID, DiffStat: q.DiffStat}, "Checked the login.\ncomplete: yes")
	sent, err := deliveryCall[protocol.MessageSent](r, r.a, "msg.send", protocol.MsgSend{Sender: r.worker, Recipient: r.caller, Type: protocol.TypeNotification, Body: notice, WorkerNotice: combined, IdempotencyKey: "fixture-handback", Files: []protocol.FileEntry{{ID: "fixture", Name: "proof.txt", Size: 0, SHA256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}}})
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(began)
	rows, err := r.s.db.Query(`SELECT body FROM messages WHERE recipient=? AND batch_id='' AND state<>'expired'`, r.caller)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var bodies []string
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, body)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if sent.Message == nil {
		t.Fatal("missing worker notice receipt")
	}
	return r, c, *sent.Message, bodies, elapsed
}

func TestWorkerHandbackCombinesCallerStepTask(t *testing.T) {
	_, _, _, old, beforeTime := handbackNoticeFixture(t, false)
	r, c, carrier, bodies, afterTime := handbackNoticeFixture(t, true)
	if len(old) != 2 {
		t.Fatalf("baseline messages=%d, want 2", len(old))
	}
	if len(bodies) != 1 {
		t.Fatalf("hand-back messages=%d, want 1: %v", len(bodies), bodies)
	}
	body := bodies[0]
	if strings.Contains(body, protocol.ChecklistMarker) || !strings.Contains(body, "Report with agent_step_report.") {
		t.Fatalf("unexpected hand-back text: %s", body)
	}
	t.Logf("Combined notice lines: %d", strings.Count(body, "\n")+1)
	contract := strings.Split(r.s.stepContract("demo", protocol.StepAccept), "\n  Project rules")[0]
	for _, want := range []string{c.ID, "step:", "Checked the login.", "complete: yes", "worktree:", contract} {
		if !strings.Contains(body, want) {
			t.Errorf("combined hand-back missing %q: %s", want, body)
		}
	}
	// The caller wrote the done list in its brief, so its accept carries none.
	if strings.Contains(body, "The login works.") {
		t.Errorf("combined hand-back repeats the done list: %s", body)
	}
	stat := "main.go | 2 +-\n1 file changed, 1 insertion(+), 1 deletion(-)"
	if strings.Count(body, stat) != 1 || strings.Count(body, "change: "+c.ID) != 1 {
		t.Fatalf("duplicate facts: %s", body)
	}
	if carrier.IdempotencyKey != "fixture-handback" || len(carrier.Files) != 1 || len(carrier.Batch) != 2 || carrier.Batch[1].ID != carrier.ID {
		t.Fatalf("notice routes lost: %+v", carrier)
	}
	var audit string
	if err := r.s.db.QueryRow(`SELECT m.batch_id FROM messages m JOIN (`+stepNoticesSQL+`) t ON t.message_id=m.id WHERE t.session_id=? LIMIT 1`, r.caller).Scan(&audit); err != nil || audit != carrier.ID {
		t.Fatalf("step audit carrier=%s: %v", audit, err)
	}
	t.Logf("Hand-back fixture bytes: before=%d after=%d; gateway dispatch before=%s after=%s", len(strings.Join(old, "")), len(body), beforeTime, afterTime)
	if dir := os.Getenv("AGENT_NET_PROOF_DIR"); dir != "" {
		carrier.Body = strings.NewReplacer(c.ID, "ch_fixture", r.worker, "s_fixture").Replace(carrier.Body)
		carrier.Batch = nil
		raw, err := json.Marshal(carrier)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "worker-handback.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("Hand-back frame:\n%s\nErrors: none", body)
}
