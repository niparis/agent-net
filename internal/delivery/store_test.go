package delivery

import (
	"errors"
	"testing"
)

func TestRejectionIsTheMessage(t *testing.T) {
	err := reject("no %s", "task")
	var r Rejection
	if !errors.As(err, &r) || r.Error() != "no task" {
		t.Fatalf("err = %v", err)
	}
}
