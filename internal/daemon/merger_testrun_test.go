package daemon

import (
	"strings"
	"testing"
)

// Every merger on any machine runs local test suites through the machine's
// admission. The brief names the slot; the command itself reports the cores.
func TestMergerFirstMessageTestRunRule(t *testing.T) {
	for _, rule := range []string{"agent-net test-run", "test slot"} {
		if !strings.Contains(MergerFirstMessage, rule) {
			t.Errorf("MergerFirstMessage lacks %q", rule)
		}
	}
	if strings.Contains(MergerFirstMessage, "parallelism") {
		t.Error("MergerFirstMessage still says test-run sets parallelism")
	}
}
