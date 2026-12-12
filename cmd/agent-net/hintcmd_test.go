package main

import (
	"strings"
	"testing"
)

// Old Claude settings files still run `agent-net hint` on Bash. An unknown
// command exits 2, which blocks the tool call and adds an error to every Bash
// call, so the command must exit 0 and print nothing.
func TestHintCommandIsANoOp(t *testing.T) {
	payload := `{"session_id":"s_1","hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"gh pr merge 12"}}`
	stdout, stderr, code := runHookCommand(t, "hint", payload)
	if code != 0 {
		t.Fatalf("exit code %d, want 0", code)
	}
	if stdout != "" || stderr != "" {
		t.Fatalf("printed stdout %q stderr %q, want nothing", stdout, stderr)
	}
}

func TestHintCommandStaysHiddenFromUsage(t *testing.T) {
	if strings.Contains(usage, "hint") {
		t.Fatalf("the hidden hint command leaked into the usage text:\n%s", usage)
	}
}
