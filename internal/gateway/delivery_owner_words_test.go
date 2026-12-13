package gateway

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// ownerApprovalRig is a change that waits for an approval to merge under the
// merge rule, and a session the owner typed to.
func ownerApprovalRig(t *testing.T, rule string) (*deliveryRig, protocol.StepReportRequest) {
	t.Helper()
	r := newDeliveryRig(t)
	if _, err := r.s.WriteSettings([]SettingsChange{{Key: "delivery.merge_authority", Level: "repo", Scope: "demo", Value: json.RawMessage(`"` + rule + `"`)}}, "owner", "test"); err != nil {
		t.Fatal(err)
	}
	id := r.submit(r.a, r.workerSubmit("feature/owner-words", commitA)).Change.Change.ID
	return r, protocol.StepReportRequest{SessionID: r.sonnet, ChangeID: id, StepRef: protocol.StepRef{Step: protocol.StepApprove, For: protocol.StepMerge},
		Result: protocol.StepResultPass, Commit: commitA, OwnerWords: "go ahead and merge it"}
}

func (r *deliveryRig) ownerTypes(session, text string) {
	r.t.Helper()
	if err := r.s.KeepOwnerWords(session, text, r.s.now(), false); err != nil {
		r.t.Fatal(err)
	}
}

// The gateway checks the quote against its own record, so words the owner
// never typed, or typed before the window, record nothing.
func TestStepReportRefusesOwnerWordsItDoesNotHave(t *testing.T) {
	t.Parallel()
	for name, typed := range map[string]func(r *deliveryRig){
		"never typed": func(r *deliveryRig) { r.ownerTypes(r.caller, "how is the queue today?") },
		"older than the window": func(r *deliveryRig) {
			r.ownerTypes(r.caller, "go ahead and merge it")
			r.clk.advance(protocol.OwnerWordsWindow + time.Minute)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, q := ownerApprovalRig(t, "ask")
			typed(r)
			_, err := r.report(r.a, q)
			t.Logf("the reporter reads: %v", err)
			if err == nil || !strings.Contains(err.Error(), "were not found in what the owner typed") {
				t.Fatalf("report: %v", err)
			}
			if got := r.get(q.ChangeID).Evidence; len(got) != 0 {
				t.Fatalf("evidence was recorded: %+v", got)
			}
		})
	}
}

func TestStepReportRefusesWorkerOwnerWords(t *testing.T) {
	t.Parallel()
	r, q := ownerApprovalRig(t, "ask")
	r.ownerTypes(r.caller, q.OwnerWords)
	if found, err := r.s.FindOwnerWords(q.OwnerWords); err != nil || !found.Found {
		t.Fatalf("test quote was not found: %+v, %v", found, err)
	}
	q.SessionID = r.worker
	if _, err := r.report(r.a, q); err == nil || !strings.Contains(err.Error(), "worker") {
		t.Fatalf("worker recorded the owner's words: %v", err)
	}
	if got := r.get(q.ChangeID).Evidence; len(got) != 0 {
		t.Fatalf("evidence was recorded: %+v", got)
	}
}

// Words approve an approval step. They never stand for a review, a test or a
// merge, and only agent-net says where they were typed.
func TestStepReportOwnerWordsAreOnlyForAnApproval(t *testing.T) {
	t.Parallel()
	r, q := ownerApprovalRig(t, "ask")
	r.ownerTypes(r.caller, q.OwnerWords)
	for _, step := range []string{protocol.StepReview, protocol.StepTest, protocol.StepMerge} {
		bad := q
		bad.StepRef = protocol.StepRef{Step: step}
		if _, err := r.report(r.a, bad); err == nil || !strings.Contains(err.Error(), "owner_words is only for an approval step") {
			t.Errorf("owner_words on %s: %v", step, err)
		}
	}
	forged := q
	forged.OwnerWords = ""
	forged.Fields = map[string]string{protocol.FieldOwnerWordsSession: r.caller}
	if _, err := r.report(r.a, forged); err == nil || !strings.Contains(err.Error(), "set by agent-net") {
		t.Errorf("a reporter set the session of the owner's words: %v", err)
	}
}

// The owner may approve a delegated step too. Their words count from a session
// that is neither the caller nor a delegate.
func TestStepReportOwnerWordsApproveADelegatedStep(t *testing.T) {
	t.Parallel()
	r, q := ownerApprovalRig(t, "delegated")
	r.ownerTypes(r.caller, q.OwnerWords)
	got, err := r.report(r.a, q)
	if err != nil || got.Evidence.By != protocol.EvidenceByOwner || got.Evidence.ReportedBy != r.sonnet {
		t.Fatalf("delegated approval on the owner's words: %+v, %v", got.Evidence, err)
	}
	if st := stepStatus(t, r.get(q.ChangeID), q.StepRef); st.State != protocol.StepStatePassed {
		t.Fatalf("approval step: %+v", st)
	}
}

func TestStepReportShortOwnerApproval(t *testing.T) {
	t.Parallel()
	r, q := ownerApprovalRig(t, "ask")
	q.OwnerWords = "yes"
	t.Log("open: change waits for owner approval to merge")
	r.ownerTypes(r.caller, "yes")
	t.Log("type: owner typed yes in the session")
	got, err := r.report(r.a, q)
	if err != nil {
		t.Fatalf("record yes approval: %v", err)
	}
	if got.Evidence.By != protocol.EvidenceByOwner {
		t.Fatalf("evidence: %+v", got.Evidence)
	}
	if st := stepStatus(t, r.get(q.ChangeID), q.StepRef); st.State != protocol.StepStatePassed {
		t.Fatalf("approval: %+v", st)
	}
	t.Log("report: approve with owner_words=yes passed; evidence by owner; errors: none")
}
