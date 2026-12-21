package gateway

import (
	"context"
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

func TestWorkerNoticeDoesNotCarryStepContract(t *testing.T) {
	_, _, carrier, bodies, _ := handbackNoticeFixture(t, true)
	if len(bodies) != 2 || len(carrier.Files) != 1 {
		t.Fatalf("handback: %+v %v", carrier, bodies)
	}
	foundTask := false
	for _, body := range bodies {
		if strings.HasPrefix(body, "[agent-net step task") && strings.Contains(body, "\ncontract:") {
			foundTask = true
		}
		if strings.HasPrefix(body, "[agent-net worker notice]") && strings.Contains(body, "\ncontract:") {
			t.Fatalf("notice contains contract: %s", body)
		}
	}
	if !foundTask {
		t.Fatalf("missing step contract: %v", bodies)
	}
}
