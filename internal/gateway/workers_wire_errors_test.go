package gateway

import (
	"errors"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A refusal from the worker store must reach a gateway caller as the gateway's
// own Rejection. The store has its own Rejection type, so a bare error would
// log as an ordinary failure and lose the refusal at the wire.

func TestRecordFixDefectUnknownChangeIsAGatewayRejection(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	if _, err := s.RecordFixDefect("ch_unknown", 2); err == nil {
		t.Fatal("a fix of an unknown change was accepted")
	} else if !errors.As(err, new(Rejection)) {
		t.Fatalf("RecordFixDefect: %v (%T), want a gateway Rejection", err, err)
	}
}

func TestSubmitWithUnknownFixIsAGatewayRejection(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	q := r.workerSubmit("agent-net/w_fix", commitB)
	q.Fixes, q.FixesSeverity = "ch_unknown", 2
	if _, err := deliveryCall[protocol.ChangeSubmitResult](r, r.a, protocol.FrameChangeSubmit, q); err == nil {
		t.Fatal("a submit that fixes an unknown change was accepted")
	} else if !errors.As(err, new(Rejection)) {
		t.Fatalf("submit with an unknown fix: %v (%T), want a gateway Rejection", err, err)
	}
}

// A start another call is relaying answers retryable, and the refusal inside
// it is still the gateway's own, so the caller keeps both facts.
func TestVerifyStartWhileStartingIsRetryableAndARejection(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	if err := s.trackWorkerStart("ref_busy", "node_1", "owner_1", "shop", "pi", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.startSession("node_1", "ref_busy", "sess_1"); err != nil {
		t.Fatal(err)
	}
	if won, err := s.claimStart("node_1", "ref_busy"); err != nil || !won {
		t.Fatalf("claimStart: won=%v err=%v", won, err)
	}
	_, err := s.verifyStart("node_1", "ref_busy", "owner_1", "sess_1")
	if err == nil {
		t.Fatal("a start being relayed was accepted")
	}
	var retry protocol.RetryableError
	if !errors.As(err, &retry) {
		t.Fatalf("verifyStart: %v (%T), want a retryable answer", err, err)
	}
	if !errors.As(err, new(Rejection)) {
		t.Fatalf("verifyStart: %v (%T), want the refusal inside it to be a gateway Rejection", err, err)
	}
}
