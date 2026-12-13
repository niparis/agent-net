package settings_test

import (
	"testing"
	"time"

	. "github.com/niparis/agent-net/internal/settings"
)

func TestWorkerEarlyQuitThreshold(t *testing.T) {
	raw, ok := FixedDefault("workers.early_quit_threshold")
	if !ok || raw != `"120s"` {
		t.Fatalf("fixed value: %q %t", raw, ok)
	}
	snap := Snapshot{Values: []Value{{Key: "workers.early_quit_threshold", Level: "network", Scope: "network", Value: []byte(`"60s"`)}}}
	if got := snap.Duration("workers.early_quit_threshold", Where{}); got != 120*time.Second {
		t.Fatalf("cut value read a stored row: %v", got)
	}
}
