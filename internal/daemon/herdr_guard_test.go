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
	herdrAllowed = func(d *Daemon, bin string) bool {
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
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return found
	}
}

func failOutsideHerdr(t *testing.T) func(string) {
	return func(bin string) {
		t.Errorf("the test resolved a herdr outside its temporary folders: %s", bin)
	}
}
