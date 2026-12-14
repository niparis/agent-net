package workers

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// Claude models through agy are not the owner's Anthropic subscription, so the
// protected rule leaves them alone (decision 0049 D4).
func TestIsProtectedIgnoresAgyClaudeModels(t *testing.T) {
	protected := protocol.ProtectedProviders{Providers: []string{"anthropic"}}
	if IsProtected("agy", "claude-sonnet-5-5-medium", protected) {
		t.Fatal("an agy Claude model is treated as protected Anthropic")
	}
	if !IsProtected("opencode", "anthropic/claude-sonnet-4", protected) {
		t.Fatal("an OpenCode Anthropic model is no longer protected")
	}
}
