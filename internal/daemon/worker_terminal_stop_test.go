package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/term"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/testpty"
)

// A command of an agy worker was stopped (process state T) by terminal job
// control and stayed so for hours: the `timeout` around it never fired, the tool
// call never returned and no message reached the worker. A worker's harness has
// no controlling terminal, but it can give its commands a pty, so no process
// below a worker may be stoppable by a terminal at all.

const (
	// envFakeTTY is the part the test binary plays: "harness" opens a pty,
	// "shell" runs a command in a group of its own, "command" uses the terminal
	// from that group.
	envFakeTTY       = "AGENT_NET_FAKE_TTY"
	envFakeTTYScript = "AGENT_NET_FAKE_TTY_SCRIPT" // a sh script for "shell" to run as the command
	envFakeTTYOut    = "AGENT_NET_FAKE_TTY_OUT"    // the file with the result
)

func fakeTTY() {
	report := func(format string, a ...any) {
		f, err := os.OpenFile(os.Getenv(envFakeTTYOut), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			os.Exit(1)
		}
		defer f.Close()
		fmt.Fprintf(f, format+"\n", a...)
	}
	next := func(part string) *exec.Cmd {
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), envFakeTTY+"="+part)
		return cmd
	}
	switch os.Getenv(envFakeTTY) {
	case "harness": // the command tool of a harness: one pty for each command
		master, tty, err := pty.Open()
		if err != nil {
			report("harness: %v", err)
			return
		}
		defer master.Close()
		cmd := next("shell")
		// Only stdin is the pty: nothing the test binary prints or probes at
		// its start then meets a terminal that no one answers.
		cmd.Stdin = tty
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
		err = cmd.Start()
		tty.Close()
		if err != nil {
			report("harness: %v", err)
			return
		}
		_ = cmd.Wait()
	case "shell": // runs the command in a group of its own, as `timeout` does
		cmd := next("command")
		if script := os.Getenv(envFakeTTYScript); script != "" {
			cmd = exec.Command("/bin/sh", "-c", script)
		}
		cmd.Stdin = os.Stdin
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			report("shell: %v", err)
			return
		}
		var status syscall.WaitStatus
		if _, err := syscall.Wait4(cmd.Process.Pid, &status, syscall.WUNTRACED, nil); err != nil {
			report("shell: %v", err)
			return
		}
		if status.Stopped() {
			report("the command was stopped by %v", status.StopSignal())
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	case "command": // a background group of the terminal
		fd, err := syscall.Open("/dev/tty", syscall.O_RDWR, 0)
		if err != nil {
			report("command: %v", err)
			return
		}
		_, err = syscall.Read(fd, make([]byte, 1))
		report("read: %v", err)
		_, err = term.MakeRaw(fd)
		report("set: %v", err)
	}
}

// plainWorker is a daemon and a worker with no OS wrapper.
func plainWorker(t *testing.T) (*Daemon, *worker) {
	t.Helper()
	state := t.TempDir()
	seedDatabase(t, state, "daemon.db", stateTemplateBytes)
	d, err := New(Config{StateDir: state, SocketPath: filepath.Join(shortDir(t), "d.sock")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.st.close() })
	w := &worker{id: "w_tty", harness: "codex", project: "shop", path: t.TempDir(),
		permissions: protocol.WorkersSandboxed, ready: make(chan struct{}), startedAt: time.Now()}
	t.Cleanup(func() { d.killGroup(w) })
	return d, w
}

// workerResult runs bin as the harness of w and returns what it wrote to the
// file named by envFakeTTYOut, once it has ended or after a few seconds. The
// file is in the worker's temp folder, which an OS wrapper lets it write.
func workerResult(t *testing.T, d *Daemon, w *worker, bin string, args []string, env map[string]string) string {
	t.Helper()
	tmp := osSandboxTmp(filepath.Join(d.cfg.StateDir, "workers", w.id))
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(tmp, "tty-result")
	_ = os.Remove(out)
	env[envFakeTTYOut] = out
	if err := d.spawnWorker(w, bin, args, workerEnv(os.Environ(), env)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-w.exited:
	case <-time.After(scaled(10 * time.Second)):
		t.Errorf("the harness did not end: a process of it is stopped")
		d.killGroup(w)
	}
	raw, err := os.ReadFile(out)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(raw))
}

// checkNoStopSignals has a command of the worker send itself the two signals a
// terminal stops a background process with. It needs no pty. The command has a
// group of its own, as under `timeout`: the kernel drops these signals for the
// harness's own group, which has no parent in its session.
func checkNoStopSignals(t *testing.T, d *Daemon, w *worker, bin string) {
	t.Helper()
	script := `kill -TTIN $$; kill -TTOU $$; echo survived >> "$` + envFakeTTYOut + `"`
	env := map[string]string{envFakeTTY: "shell", envFakeTTYScript: script}
	if got := workerResult(t, d, w, bin, nil, env); got != "survived" {
		t.Errorf("a command of the worker: %q, want %q (log: %s)", got, "survived", d.workerLogTail(w))
	}
}

// checkPtyCommand runs the fake harness bin, whose command reads and sets its
// pty from the background: the read fails and the setting goes through.
func checkPtyCommand(t *testing.T, d *Daemon, w *worker, bin string) {
	t.Helper()
	want := "read: " + syscall.EIO.Error() + "\nset: <nil>"
	if got := workerResult(t, d, w, bin, nil, map[string]string{envFakeTTY: "harness"}); got != want {
		t.Errorf("a command on a pty of the worker: %q, want %q (log: %s)", got, want, d.workerLogTail(w))
	}
}

func TestWorkerCommandIsNotStoppedByTerminalSignals(t *testing.T) {
	d, w := plainWorker(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	checkNoStopSignals(t, d, w, exe)
}

func TestWorkerCommandOnAPtyGetsAnErrorNotAStop(t *testing.T) {
	testpty.Skip(t)
	d, w := plainWorker(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	checkPtyCommand(t, d, w, exe)
}

// The same inside the OS wrapper of this machine, with the opt-in of
// TestRealSandboxWriteFence (TestOSSandboxBwrapNoTerminalStop runs it on Linux
// without).
func TestRealSandboxNoTerminalStop(t *testing.T) {
	requireRealSandbox(t)
	checkWrappedNoTerminalStop(t)
}

func checkWrappedNoTerminalStop(t *testing.T) {
	t.Helper()
	t.Run("signals", func(t *testing.T) {
		d, w, _ := sandboxWorker(t, protocol.WorkersSandboxed)
		checkNoStopSignals(t, d, w, sandboxHarnessCopy(t))
	})
	t.Run("pty", func(t *testing.T) {
		testpty.Skip(t)
		d, w, _ := sandboxWorker(t, protocol.WorkersSandboxed)
		checkPtyCommand(t, d, w, sandboxHarnessCopy(t))
	})
}
