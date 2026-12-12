package daemon

import (
	"strings"
	"testing"
)

// Every merger on any machine runs local test suites through the machine's
// admission, so the rule sits in the first message rather than in one
// session's own wrapper.
func TestMergerFirstMessageTestRunRule(t *testing.T) {
	for _, rule := range []string{"agent-net test-run", "test slot", "parallelism"} {
		if !strings.Contains(MergerFirstMessage, rule) {
			t.Errorf("MergerFirstMessage lacks %q", rule)
		}
	}
}

// One test-run call can hold several independent suites at once, and the brief
// says so: mergers ran Rust and Godot back to back under a slot that offered
// seven cores. It also says where the job count comes from.
func TestMergerFirstMessageParallelSuites(t *testing.T) {
	for _, rule := range []string{
		"Run independent suites side by side",
		"AGENT_NET_TEST_JOBS",
		"one build target folder per toolchain",
	} {
		if !strings.Contains(MergerFirstMessage, rule) {
			t.Errorf("MergerFirstMessage lacks %q", rule)
		}
	}
}
