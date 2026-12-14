package daemon

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// No test of this package may run the machine's own herdr: it would start a
// real server, or message the owner's. TestMain calls guardHerdr, and the
// node helpers give each daemon failOutsideHerdr.

// guardHerdr refuses every herdr outside the temporary folders. It returns
// those that a daemon without a test of its own resolved.
func guardHerdr() func() []string {
	allow, found := herdrGuard()
	herdrAllowed = allow
	return found
}

// herdrGuard is the check and what it recorded, apart from the hook, so that a
// test can ask one of its own.
func herdrGuard() (func(*Daemon, string) bool, func() []string) {
	var roots []string
	for _, dir := range []string{os.TempDir(), os.Getenv("GOTMPDIR"), "/tmp"} {
		if dir == "" {
			continue
		}
		roots = append(roots, filepath.Clean(dir))
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			roots = append(roots, real)
		}
	}
	var mu sync.Mutex
	var found []string
	allow := func(d *Daemon, bin string) bool {
		// With no herdr installed there is nothing to resolve. The daemon
		// still asks to run "", and fails at that as it does outside tests.
		if bin == "" {
			return true
		}
		path := filepath.Clean(bin)
		if real, err := filepath.EvalSymlinks(path); err == nil {
			path = real
		}
		if slices.ContainsFunc(roots, func(root string) bool {
			return strings.HasPrefix(path, root+string(filepath.Separator))
		}) {
			return true
		}
		if fail := d.cfg.testOutsideHerdr; fail != nil {
			fail(bin)
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		found = append(found, bin)
		return false
	}
	return allow, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(found)
	}
}

func TestHerdrGuardRecordsOnlyAHerdrThatIsThere(t *testing.T) {
	allow, found := herdrGuard()
	d := &Daemon{}
	if !allow(d, "") || len(found()) != 0 {
		t.Errorf("no herdr installed: refused or recorded %q", found())
	}
	if allow(d, "/bin/sh") || !slices.Equal(found(), []string{"/bin/sh"}) {
		t.Errorf("a herdr outside the temporary folders: allowed or not recorded %q", found())
	}
}

func failOutsideHerdr(t *testing.T) func(string) {
	return func(bin string) {
		t.Errorf("the test resolved a herdr outside its temporary folders: %s", bin)
	}
}
