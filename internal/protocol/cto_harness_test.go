package protocol

import (
	"slices"
	"strings"
	"testing"
)

func TestCheckCTOHarness(t *testing.T) {
	if !slices.Equal(CTOHarnesses, []string{"claude", "codex"}) {
		t.Errorf("CTOHarnesses = %v", CTOHarnesses)
	}
	for _, h := range CTOHarnesses {
		if err := CheckCTOHarness(h); err != nil {
			t.Errorf("%s: %v", h, err)
		}
	}
	if err := CheckCTOHarness("opencode"); err == nil || !strings.Contains(err.Error(), "use claude, codex") {
		t.Errorf("opencode: %v", err)
	}
	if err := CheckCTOHarness("pi"); err == nil || err.Error() != "Pi cannot be woken by a message yet" {
		t.Errorf("pi: %v", err)
	}
	if err := CheckCTOHarness("other"); err == nil || !strings.Contains(err.Error(), `bad CTO harness "other"`) {
		t.Errorf("other: %v", err)
	}
}
