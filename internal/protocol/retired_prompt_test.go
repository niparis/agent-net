package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRetiredPromptStampIgnored(t *testing.T) {
	var msg Message
	if err := json.Unmarshal([]byte(`{"body":"review the change","owner_instruction":"retired stamp"}`), &msg); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "owner_instruction") {
		t.Fatalf("retired stamp survives: %s", raw)
	}
}
