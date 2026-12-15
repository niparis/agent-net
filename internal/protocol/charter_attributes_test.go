package protocol

import (
	"reflect"
	"testing"
)

// The charter has one canonical attribute list. It is what the form edits and
// what a value is checked against.
func TestCharterAttributesAreTheEditableFields(t *testing.T) {
	want := []string{"purpose", "maturity", "accepts", "refuses", "feature_requests", "escalate", "maturity_note", "rules"}
	if !reflect.DeepEqual(CharterAttributes, want) {
		t.Fatalf("attributes = %v, want %v", CharterAttributes, want)
	}
	for _, attr := range want {
		if !ValidCharterAttribute(attr) {
			t.Errorf("%s is not valid", attr)
		}
	}
	for _, gone := range []string{"consumers", "needs", "notes", "judge_consumers", ""} {
		if ValidCharterAttribute(gone) {
			t.Errorf("%q is valid, want it refused", gone)
		}
	}
}
