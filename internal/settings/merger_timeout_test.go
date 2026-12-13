package settings

import (
	"encoding/json"
	"testing"
	"time"
)

func TestMergerTestTimeoutSetting(t *testing.T) {
	raw, ok := FixedDefault("merger.test_timeout")
	if !ok {
		t.Fatal("merger.test_timeout is not a fixed value")
	}
	var text string
	if err := json.Unmarshal([]byte(raw), &text); err != nil {
		t.Fatal(err)
	}
	got, err := time.ParseDuration(text)
	if err != nil {
		t.Fatalf("%q: %v", text, err)
	}
	if got != 90*time.Minute {
		t.Fatalf("default %s, want 90m", got)
	}
}
