package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// Every merger on any machine runs local test suites through the machine's
// admission. The brief names the slot; the command itself reports the cores.
func TestMergerFirstMessageTestRunRule(t *testing.T) {
	g, n, _, nativeID := claudeCharterSession(t)
	assignCharterMerger(t, g, n, nativeID)
	sid := n.adapter.host.SessionID("claude", nativeID)
	raw, err := n.d.call(context.Background(), "context.get", protocol.PolicyGet{SessionID: sid})
	if err != nil {
		t.Fatal(err)
	}
	var result protocol.PolicyResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	for _, text := range []struct{ name, value string }{
		{"MergerBrief", protocol.MergerBrief},
		{"ContextText", result.Charter},
	} {
		for _, rule := range []string{"agent-net test-run", "test slot"} {
			if !strings.Contains(text.value, rule) {
				t.Errorf("%s lacks %q", text.name, rule)
			}
		}
		if strings.Contains(text.value, "parallelism") {
			t.Errorf("%s still says test-run sets parallelism", text.name)
		}
	}
}
