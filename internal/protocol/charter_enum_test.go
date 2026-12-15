package protocol

import (
	"testing"
)

func TestCharterValueAttributes(t *testing.T) {
	for _, attr := range []string{"feature_requests", "escalate", "consumers", "needs", "notes", "maturity", "maturity_note"} {
		if _, err := CleanCharterValue(attr, "x"); err == nil {
			t.Fatalf("accepted %s", attr)
		}
	}
	for _, attr := range []string{"rules", "purpose"} {
		if _, err := CleanCharterValue(attr, "house style"); err != nil {
			t.Fatal(err)
		}
	}
}
