package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/testpty"
)

// An older herdr server, on a real herdr, in a temporary config folder of its
// own. One herdr cannot speak two protocols, so a shim refuses `pane list` the
// way herdr's CLI does until the server has handed over. The handoff itself is
// herdr's own.
func TestHerdrOlderServerRealHerdr(t *testing.T) {
	real := os.Getenv("AGENT_NET_HERDR_BIN")
	if !filepath.IsAbs(real) || !isExecutable(real) {
		t.Skip("set AGENT_NET_HERDR_BIN to a herdr binary to run against a real herdr")
	}
	testpty.Skip(t) // herdr opens a pty for the pane
	// Socket paths must stay short, so not under t.TempDir.
	root, err := os.MkdirTemp("", "hol")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg"))
	t.Setenv("AGENT_NET_STATE_DIR", filepath.Join(root, "state"))
	t.Setenv("SHELL", "/bin/sh")
	for _, k := range []string{"HERDR_CONFIG_PATH", "HERDR_SESSION", "HERDR_SOCKET_PATH"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	if err := os.MkdirAll(filepath.Join(root, "home"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeHerdrStateFile(filepath.Join(root, "xdg", "herdr", "config.toml"), []byte("onboarding = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	upgraded := filepath.Join(root, "upgraded")
	shim := filepath.Join(root, "herdr")
	writeExecutable(t, shim, `#!/bin/sh
[ "$1 $2" = "server --handoff-import" ] && : > `+shellQuote(upgraded)+`
if [ "$1 $2" = "pane list" ] && [ ! -f `+shellQuote(upgraded)+` ]; then
  printf '%s\n' `+shellQuote(olderHerdrServer)+` >&2
  exit 1
fi
exec `+shellQuote(real)+` "$@"
`)

	server := exec.Command(real, "--session", agentNetHerdrSession, "server")
	server.Env = herdrCleanEnv()
	server.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	go server.Wait()
	t.Cleanup(func() {
		stop := exec.Command(real, "--session", agentNetHerdrSession, "server", "stop")
		stop.Env = herdrCleanEnv()
		_ = stop.Run()
	})
	d := &Daemon{}
	var socket string
	waitFor(t, "agent-net's herdr server", 10*time.Second, func() bool {
		s, running, err := d.agentNetHerdrSocket(real)
		socket = s
		return err == nil && running
	})
	oldPID, err := herdrServerPID(socket)
	if err != nil {
		t.Fatal(err)
	}
	// A program that runs in a pane, as a Pi session does.
	mustHerdr := func(args ...string) string {
		out, err := d.herdrRun(real, socket, args...)
		if err != nil {
			t.Fatalf("herdr %v: %v", args, err)
		}
		return string(out)
	}
	mustHerdr("workspace", "create", "--label", "kept")
	panes, err := d.herdrPanes(real, socket)
	if err != nil || len(panes) != 1 {
		t.Fatalf("panes %+v %v", panes, err)
	}
	pidFile := filepath.Join(root, "pid")
	mustHerdr("pane", "run", panes[0].PaneID, "sh -c 'echo $$ > "+pidFile+"; exec sleep 60'")
	var program int
	waitFor(t, "the program in the pane", 10*time.Second, func() bool {
		raw, _ := os.ReadFile(pidFile)
		program, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		return program > 1
	})
	t.Cleanup(func() { _ = syscall.Kill(program, syscall.SIGTERM) })

	got, err := d.agentNetHerdr(shim)
	if err != nil || got != socket {
		t.Fatalf("agentNetHerdr: %q %v", got, err)
	}
	if pid, err := herdrServerPID(socket); err != nil || pid == oldPID {
		t.Fatalf("server pid %d, was %d: %v", pid, oldPID, err)
	}
	if err := syscall.Kill(program, 0); err != nil {
		t.Fatalf("the program in the pane ended: %v", err)
	}
	after, err := d.herdrPanes(shim, socket)
	if err != nil || len(after) != 1 {
		t.Fatalf("panes after %+v %v", after, err)
	}
}
