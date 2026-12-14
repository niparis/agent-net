package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/niparis/agent-net/internal/testpty"
)

// startTUIOnPTY runs the real `agent-net tui` on a private terminal and returns
// once its screen is up. The terminal is not its controlling one, so closing it
// sends no SIGHUP: that is the state of a TUI that lost its terminal. No daemon
// listens on the socket, and every path is a temp dir.
func startTUIOnPTY(t *testing.T) (*exec.Cmd, *os.File) {
	t.Helper()
	if os.Getenv("AGENT_NET_TUI_HELPER") == "1" {
		os.Args = []string{"agent-net", "tui"}
		main()
	}
	testpty.Skip(t)
	master, tty, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = master.Close() })
	defer tty.Close()
	if err := pty.Setsize(master, &pty.Winsize{Rows: 34, Cols: 120}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = childEnv("AGENT_NET_TUI_HELPER=1", "TERM=xterm-256color", "HERDR_ENV=", "HOME="+dir,
		"AGENT_NET_CONFIG_DIR="+filepath.Join(dir, "config"),
		"AGENT_NET_STATE_DIR="+filepath.Join(dir, "state"),
		"AGENT_NET_SOCKET="+filepath.Join(dir, "none.sock"),
		"AGENT_NET_GATEWAY_DATA="+filepath.Join(dir, "gateway"),
		"AGENT_NET_CLAUDE_SESSIONS_DIR="+filepath.Join(dir, "claude"))
	// The race detector reports on stderr, which the terminal would swallow.
	stderr, err := os.Create(filepath.Join(dir, "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		out, err := os.ReadFile(stderr.Name())
		if t.Failed() && err == nil {
			t.Logf("tui stderr:\n%s", out)
		}
		_ = stderr.Close()
	})
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// A child that never draws or never exits must not hang the test.
	stuck := time.AfterFunc(20*time.Second, func() { _ = cmd.Process.Kill() })
	t.Cleanup(func() {
		stuck.Stop()
		_ = cmd.Process.Kill()
	})
	var seen []byte
	buf := make([]byte, 4096)
	for !bytes.Contains(seen, []byte("\x1b[?1049h")) {
		n, err := master.Read(buf)
		seen = append(seen, buf[:n]...)
		if err != nil {
			t.Fatalf("no screen: %v; output %q", err, seen)
		}
	}
	return cmd, master
}

// wantCleanExit waits for the TUI to end by itself. A forced or killed exit is
// an error here.
func wantCleanExit(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	start := time.Now()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("tui exit: %v", err)
		}
		t.Logf("tui %d exited after %v", cmd.Process.Pid, time.Since(start))
	case <-time.After(5 * time.Second):
		t.Fatalf("tui %d is still running", cmd.Process.Pid)
	}
}

func TestTUIExitsWhenItsTerminalCloses(t *testing.T) {
	cmd, master := startTUIOnPTY(t)
	if err := master.Close(); err != nil {
		t.Fatal(err)
	}
	wantCleanExit(t, cmd)
}

func TestTUIExitsOnSIGTERM(t *testing.T) {
	cmd, master := startTUIOnPTY(t)
	// Keep reading, as a live terminal does, while the TUI restores it.
	go func() {
		buf := make([]byte, 4096)
		for {
			if _, err := master.Read(buf); err != nil {
				return
			}
		}
	}()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	wantCleanExit(t, cmd)
}
