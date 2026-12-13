//go:build unix

package tui

import (
	"errors"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/term"
)

// ignoreTerminalStop keeps a teardown running after the terminal is gone.
// Restoring its state from the background raises SIGTTOU, which stops the
// process, and a stopped process never handles SIGTERM.
func ignoreTerminalStop() { signal.Ignore(syscall.SIGTTOU) }

// terminalAlive remembers which terminals the process started with, and reports
// false once one of them is gone. It covers the case where no read ends.
func terminalAlive() func() bool {
	in := term.IsTerminal(int(os.Stdin.Fd()))
	out := term.IsTerminal(int(os.Stdout.Fd()))
	controlling := openControllingTerminal() == nil
	return func() bool {
		return (!in || term.IsTerminal(int(os.Stdin.Fd()))) &&
			(!out || term.IsTerminal(int(os.Stdout.Fd()))) &&
			(!controlling || !errors.Is(openControllingTerminal(), syscall.ENXIO))
	}
}

// openControllingTerminal fails with ENXIO when the process has none.
func openControllingTerminal() error {
	f, err := os.OpenFile("/dev/tty", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return err
	}
	return f.Close()
}
