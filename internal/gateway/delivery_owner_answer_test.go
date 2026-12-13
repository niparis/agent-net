package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// ownerSessionOn makes an online owner pseudo-session on a node, the session
// the gateway checks for an owner answer.
func ownerSessionOn(t *testing.T, s *Store, node string) string {
	t.Helper()
	id, err := s.UpsertSession(node, protocol.SessionInfo{Harness: protocol.OwnerHarness, NativeID: protocol.OwnerNativeID, Status: "idle"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE sessions SET online=1 WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	return id
}

// An owner merge approval reaches the CTO as a request that ends with the
// call that records it on the owner's quoted words. It is a CTO operation: the
// CTO has no agent_step_report.
func TestOwnerApprovalRequestNamesTheCTOCall(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	cto := ctoSession(t, r.s, r.a)
	if _, err := r.s.WriteSettings([]SettingsChange{{Key: "delivery.merge_authority", Level: "repo", Scope: "demo", Value: json.RawMessage(`"ask"`)}}, "owner", "test"); err != nil {
		t.Fatal(err)
	}
	id := r.submit(r.a, r.workerSubmit("feature/owner-answer", commitA)).Change.Change.ID

	var body string
	for _, m := range messagesTo(t, r.s, cto) {
		if strings.Contains(m.body, id) && strings.Contains(m.body, "Approve merge") {
			body = m.body
		}
	}
	if body == "" {
		t.Fatalf("no owner approval request to the CTO: %+v", messagesTo(t, r.s, cto))
	}
	call := `cto_op {"method":"delivery_owner_answer","args":{"change":"` + id + `","commit":"` + commitA + `","for":"merge","owner_words":"<quote the owner's words>","result":"pass","step":"approve"}}`
	t.Logf("the CTO receives:\n%s", body)
	if !strings.HasSuffix(body, call) {
		t.Fatalf("request does not end with %q:\n%s", call, body)
	}
}

// A gateway start queues every open ask again. A step the CTO was already
// asked about stays quiet when a release rewords the ask or the change moves to
// another caller session. A new revision is asked once.
func TestOwnerApprovalIsAskedOncePerRevision(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	cto := ctoSession(t, r.s, r.a)
	if _, err := r.s.WriteSettings([]SettingsChange{{Key: "delivery.merge_authority", Level: "repo", Scope: "demo", Value: json.RawMessage(`"delegated"`)}}, "owner", "test"); err != nil {
		t.Fatal(err)
	}
	id := r.submit(r.a, r.workerSubmit("feature/asked-once", commitA)).Change.Change.ID
	gatewayStart := func(after string, want int) {
		t.Helper()
		if err := r.s.backfillDeliveryTasks(); err != nil {
			t.Fatal(err)
		}
		got := 0
		for _, m := range messagesTo(t, r.s, cto) {
			if strings.HasPrefix(m.key, "owner_item:step:"+id+":") {
				got++
			}
		}
		if got != want {
			t.Fatalf("after %s the CTO has %d asks, want %d: %+v", after, got, want, messagesTo(t, r.s, cto))
		}
	}
	gatewayStart("the first ask", 1)

	// The stored key ends in a hash of the text the sending release used.
	if _, err := r.s.db.Exec(`UPDATE messages SET body='older wording', idem_key=substr(idem_key,1,length(idem_key)-12)||'000000000000' WHERE recipient=?`, cto); err != nil {
		t.Fatal(err)
	}
	gatewayStart("a reworded release", 1)

	if _, err := r.s.db.Exec(`UPDATE delivery_changes SET caller=? WHERE id=?`, r.sonnet, id); err != nil {
		t.Fatal(err)
	}
	gatewayStart("a caller handover", 1)

	r.submit(r.a, r.workerSubmit("feature/asked-once", commitB))
	gatewayStart("a new revision", 2)
}

// The CTO completes an owner merge approval on the owner's quoted words. The
// evidence records the owner, no Desk item is stored, and the approval passes.
func TestDeliveryOwnerAnswerCompletesAnOwnerApproval(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	if _, err := r.s.WriteSettings([]SettingsChange{{Key: "delivery.merge_authority", Level: "repo", Scope: "demo", Value: json.RawMessage(`"ask"`)}}, "owner", "test"); err != nil {
		t.Fatal(err)
	}
	id := r.submit(r.a, r.workerSubmit("feature/owner-complete", commitA)).Change.Change.ID
	ref := protocol.StepRef{Step: protocol.StepApprove, For: protocol.StepMerge}
	words := "go ahead and merge it"
	owner := ownerSessionOn(t, r.s, r.a)
	result, err := deliveryCall[protocol.StepReportResult](r, r.a, protocol.FrameDeliveryOwnerAnswer, protocol.DeliveryOwnerAnswerFrame{
		Request: protocol.DeliveryOwnerAnswerRequest{Change: id, StepRef: ref, Result: protocol.StepResultPass, Commit: commitA, OwnerWords: words},
		Owner:   owner, Session: r.caller, By: "cto", WordsVerified: true,
	})
	if err != nil {
		t.Fatalf("owner answer: %v", err)
	}
	if result.Evidence.By != protocol.EvidenceByOwner || result.Evidence.ReportedBy != r.caller || result.Evidence.Commit != commitA {
		t.Fatalf("evidence: %+v", result.Evidence)
	}
	if got := r.get(id).Change.State; got != protocol.ChangeOpen {
		t.Fatalf("state after owner approval = %s", got)
	}
	if st := stepStatus(t, r.get(id), ref); st.State != protocol.StepStatePassed || st.Evidence == nil {
		t.Fatalf("approval step after the owner answer: %+v", st)
	}
}

// Without verified owner words, an @owner step is still refused, so the
// existing writer approval rule keeps its force.
func TestDeliveryOwnerAnswerNeedsVerifiedOwnerWords(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	if _, err := r.s.WriteSettings([]SettingsChange{{Key: "delivery.merge_authority", Level: "repo", Scope: "demo", Value: json.RawMessage(`"ask"`)}}, "owner", "test"); err != nil {
		t.Fatal(err)
	}
	id := r.submit(r.a, r.workerSubmit("feature/owner-no-words", commitA)).Change.Change.ID
	ref := protocol.StepRef{Step: protocol.StepApprove, For: protocol.StepMerge}
	owner := ownerSessionOn(t, r.s, r.a)
	// A plain step report cannot claim the owner's approval, even with words.
	if _, err := r.report(r.a, protocol.StepReportRequest{SessionID: r.caller, ChangeID: id, StepRef: ref,
		Result: protocol.StepResultPass, Commit: commitA, DoneBy: protocol.EvidenceByOwner}); err == nil {
		t.Fatal("a plain step report completed an @owner step")
	}
	// The owner answer frame refuses unverified words.
	for _, frame := range []protocol.DeliveryOwnerAnswerFrame{
		{Request: protocol.DeliveryOwnerAnswerRequest{Change: id, StepRef: ref, Result: protocol.StepResultPass, Commit: commitA, OwnerWords: "go ahead"},
			Owner: owner, Session: r.caller, By: "cto"},
		{Request: protocol.DeliveryOwnerAnswerRequest{Change: id, StepRef: ref, Result: protocol.StepResultPass, Commit: commitA},
			Owner: owner, Session: r.caller, By: "cto", WordsVerified: true},
	} {
		if _, err := deliveryCall[protocol.StepReportResult](r, r.a, protocol.FrameDeliveryOwnerAnswer, frame); err == nil {
			t.Fatalf("owner answer without verified words was accepted: %+v", frame)
		}
	}
}
