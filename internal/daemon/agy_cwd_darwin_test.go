package daemon

import (
	"os"
	"path/filepath"
	"testing"
)

// A loaded Mac can take longer than half a second to run lsof. With no folder a
// live agy is not registered, so the gateway shows it offline.
func TestAgyProcessCwdWaitsForASlowLsof(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "lsof"), []byte("#!/bin/sh\nsleep 0.7\necho n/work/shop\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if got := agyProcessCwd(1234); got != "/work/shop" {
		t.Fatalf("folder = %q, want /work/shop", got)
	}
}
