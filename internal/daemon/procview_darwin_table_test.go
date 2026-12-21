//go:build darwin

package daemon

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProcessTableUsesStableLocale(t *testing.T) {
	dir := t.TempDir()
	seen := filepath.Join(dir, "locale")
	ps := filepath.Join(dir, "ps")
	script := "#!/bin/sh\nprintf '%s' \"$LC_ALL\" > \"$FAKE_PS_LOCALE\"\nprintf '401 1 501 S Mon Jan  2 15:04:05 2023 0 example\\n'\n"
	if err := os.WriteFile(ps, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("LC_ALL", "fr_FR.UTF-8")
	t.Setenv("FAKE_PS_LOCALE", seen)
	if _, err := readProcTable(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(seen)
	if err != nil || string(raw) != "C" {
		t.Fatalf("ps locale = %q, err %v; want C", raw, err)
	}
}
