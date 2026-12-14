package delivery

import (
	"errors"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestStepAboutIDRoundTrips(t *testing.T) {
	ref := protocol.StepRef{Step: protocol.StepApprove, For: protocol.StepMerge, AfterMerge: true}
	about := StepAboutID("ch_1", 3, ref, "abc123")
	changeID, revision, got, commit, ok := ParseStepAboutID(about)
	if !ok || changeID != "ch_1" || revision != 3 || got != ref || commit != "abc123" {
		t.Fatalf("parse %q = %q %d %+v %q %v", about, changeID, revision, got, commit, ok)
	}
}

func TestParseStepAboutIDRefusesBadInput(t *testing.T) {
	for _, about := range []string{"", "ch_1", "ch_1:x:approve::0:c"} {
		if _, _, _, _, ok := ParseStepAboutID(about); ok {
			t.Errorf("parse %q accepted", about)
		}
	}
}

func TestRejectionIsTheMessage(t *testing.T) {
	err := reject("no %s", "task")
	var r Rejection
	if !errors.As(err, &r) || r.Error() != "no task" {
		t.Fatalf("err = %v", err)
	}
}
