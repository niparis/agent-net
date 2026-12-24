package protocol

import (
	"strings"
	"testing"
)

// A Claude model name is an alias Claude Code takes, or the full id of the
// form claude-<family>-<version>. Any well-formed id is accepted, including one
// this build has never seen. Claude Code refuses an id it does not know.
func TestResolveClaudeModel(t *testing.T) {
	for _, tt := range []struct {
		query, want string
		ok          bool
	}{
		{"sonnet", "claude-sonnet-5-6", true},
		{"opus", "claude-opus-5-6", true},
		{"haiku", "claude-haiku-5-5", true},
		{"sonnet:high", "claude-sonnet-5-6:high", true},
		{"claude-sonnet-5-6", "claude-sonnet-5-6", true},
		{"claude-sonnet-7-1", "claude-sonnet-7-1", true},
		{"claude-haiku-4-5-20251001", "claude-haiku-4-5-20251001", true},
		{"claude-sonnet-5-20260801", "claude-sonnet-5-20260801", true},
		{"claude-sonnet", "", false},
		{"gpt-6", "", false},
		{"sonnet-5", "", false},
		{"anthropic/claude-sonnet-5-6", "", false},
	} {
		t.Run(tt.query, func(t *testing.T) {
			got, err := ResolveClaudeModel(tt.query)
			if tt.ok != (err == nil) || got != tt.want {
				t.Fatalf("ResolveClaudeModel(%q) = %q, %v; want %q ok=%v", tt.query, got, err, tt.want, tt.ok)
			}
			if err != nil && !strings.Contains(err.Error(), "is not a Claude model id") {
				t.Fatalf("refusal does not say what is wrong: %v", err)
			}
		})
	}
}
