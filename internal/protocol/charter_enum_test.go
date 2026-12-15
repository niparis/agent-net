package protocol

import (
	"testing"
)

func TestCharterValueAttributes(t *testing.T) {
	for _, attr := range []string{"accepts", "refuses", "rules", "feature_requests", "escalate", "consumers", "needs", "notes", "maturity", "maturity_note"} {
		if _, err := CleanCharterValue(attr, "x"); err == nil {
			t.Fatalf("accepted %s", attr)
		}
	}
	if _, err := CleanCharterValue("purpose", "house style"); err != nil {
		t.Fatal(err)
	}
}
