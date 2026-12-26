package daemon

import (
	"fmt"
	"os/exec"
	"runtime"
)

// startNoTerminalStop starts cmd with SIGTTIN and SIGTTOU blocked. The process
// and what it starts inherit the block, so terminal job control cannot stop
// them: a read from the background of a terminal fails with EIO, and a write or
// a terminal setting goes through. A program that clears the signal mask of its
// children drops the block for them (Node does; Go and the shells keep it).
//
// A worker's harness has no controlling terminal (a session of its own, no
// terminal on stdin), but it can give its commands a pty, and a command that
// moves to a group of its own there, as under `timeout`, is in that terminal's
// background. Once stopped it never ends: the tool call does not return and no
// message reaches the worker.
//
// Blocked, not ignored: a program can set an ignored signal back to its default
// for what it starts (`timeout` does), but the mask stays.
func startNoTerminalStop(cmd *exec.Cmd) error {
	// A child gets the mask of the thread that starts it.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	restore, err := blockTerminalStops()
	if err != nil {
		return fmt.Errorf("cannot block the terminal stop signals: %w", err)
	}
	defer restore()
	return cmd.Start()
}
