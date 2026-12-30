package providererr

import (
	"testing"
	"time"
)

// Cursor refuses a model the account does not include. That is a provider's
// model error. It is not a usage limit: a limit would park the session.
func TestCursorModelRefusalIsAModelFailureNotALimit(t *testing.T) {
	const refusal = "ActionRequiredError: Muse Ember 1.1 is not included in your weekly usage Buy credits or switch to a Grok model to continue."
	if !Failure(refusal) {
		t.Error("the refusal is not a provider failure")
	}
	if _, ok := Limit(refusal, time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)); ok {
		t.Error("the refusal reads as a usage limit")
	}
}
