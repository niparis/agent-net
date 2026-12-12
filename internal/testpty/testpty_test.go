package testpty

import (
	"os"
	"syscall"
	"testing"
)

func TestSkipOnlyWhenOpenptyIsRefused(t *testing.T) {
	refused := func(err error) func() (*os.File, *os.File, error) {
		return func() (*os.File, *os.File, error) { return nil, nil, err }
	}
	for _, c := range []struct {
		name  string
		open  func() (*os.File, *os.File, error)
		skips bool
	}{
		{"opens", os.Pipe, false},
		{"not permitted", refused(&os.PathError{Op: "open", Path: "/dev/ptmx", Err: syscall.EPERM}), true},
		{"access denied", refused(syscall.EACCES), true},
		{"other error", refused(&os.PathError{Op: "open", Path: "/dev/ptmx", Err: syscall.ENOENT}), false},
	} {
		reached := false
		t.Run(c.name, func(t *testing.T) {
			skip(t, c.open)
			reached = true
		})
		if reached == c.skips {
			t.Errorf("%s: skipped = %v, want %v", c.name, !reached, c.skips)
		}
	}
}
