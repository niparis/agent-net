// Package testpty lets a test that needs a pseudo-terminal skip itself in a
// sandbox that refuses openpty. It is imported by tests only.
package testpty

import (
	"errors"
	"io/fs"
	"os"
	"testing"

	"github.com/creack/pty"
)

// Skip skips the test when openpty is refused with a permission error. Any
// other result lets the test run, so a real pty failure still fails it.
func Skip(t testing.TB) {
	t.Helper()
	skip(t, pty.Open)
}

func skip(t testing.TB, open func() (*os.File, *os.File, error)) {
	t.Helper()
	master, tty, err := open()
	if err == nil {
		master.Close()
		tty.Close()
		return
	}
	if errors.Is(err, fs.ErrPermission) {
		t.Skipf("openpty is refused in this sandbox (%v); the merge queue CI runs this test (decision 0164)", err)
	}
}
