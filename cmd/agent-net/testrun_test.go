package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/lowprio"
)

func envValue(env []string, key string) (string, bool) {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if strings.HasPrefix(env[i], prefix) {
			return strings.TrimPrefix(env[i], prefix), true
		}
	}
	return "", false
}

func TestTestRunEnvAppendsGoFlags(t *testing.T) {
	t.Setenv("GOFLAGS", "-count=1")
	t.Setenv("GOMAXPROCS", "8")
	env := testRunEnv(5)
	if got, _ := envValue(env, "GOMAXPROCS"); got != "5" {
		t.Errorf("GOMAXPROCS = %q, want 5", got)
	}
	if got, _ := envValue(env, "GOFLAGS"); got != "-count=1 -p=5" {
		t.Errorf("GOFLAGS = %q, want the old value with -p=5 appended", got)
	}
	for _, key := range []string{"GOMAXPROCS=", "GOFLAGS="} {
		count := 0
		for _, e := range env {
			if strings.HasPrefix(e, key) {
				count++
			}
		}
		if count != 1 {
			t.Errorf("%s appears %d times, want one", key, count)
		}
	}
}

func TestTestRunEnvWithoutOldGoFlags(t *testing.T) {
	t.Setenv("GOFLAGS", "")
	os.Unsetenv("GOFLAGS")
	env := testRunEnv(2)
	if got, _ := envValue(env, "GOFLAGS"); got != "-p=2" {
		t.Errorf("GOFLAGS = %q, want -p=2", got)
	}
}

func TestTestRunReturnsTheCommandExitCode(t *testing.T) {
	code, err := runTestCommand(context.Background(), []string{"sh", "-c", "exit 7"}, 1, 5*time.Second, &bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if code != 7 {
		t.Fatalf("exit code %d, want 7", code)
	}
}

func TestTestRunKillsProcessGroupAtTimeout(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	script := `sleep 30 & echo $! > "$1"; wait`
	var out bytes.Buffer
	start := time.Now()
	// Long enough for the shell to write the pid on a loaded machine.
	code, err := runTestCommand(context.Background(), []string{"sh", "-c", script, "sh", pidFile}, 1, 2*time.Second, &out, &out)
	if err != nil {
		t.Fatal(err)
	}
	if code != testRunTimeoutExit {
		t.Fatalf("exit code %d, want %d (timed out) after %s", code, testRunTimeoutExit, time.Since(start))
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("child pid %q: %v", raw, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("child %d of the suite is still alive after the timeout", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A suite is heavy work next to the gateway and the daemon, so it and what it
// starts run at the lowest priority. The child is this test binary, which
// waits until it sees that priority and then starts a child of its own.
func TestTestRunChildRunsAtLowestPriority(t *testing.T) {
	lowprio.SkipIfDenied(t)
	t.Setenv("AGENT_NET_NICE_HELPER", "suite")
	var out bytes.Buffer
	code, err := runTestCommand(context.Background(), []string{os.Args[0], "-test.run=^TestHelperPrintPriority$"}, 1, time.Minute, &out, &out)
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 {
		t.Fatalf("helper exit code %d; output %s", code, out.String())
	}
	for _, want := range []string{"PRIORITY=suite:19 ", "PRIORITY=child:19 "} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("suite output %q, want %q", out.String(), want)
		}
	}
}

// TestHelperPrintPriority is the child of TestTestRunChildRunsAtLowestPriority.
func TestHelperPrintPriority(t *testing.T) {
	role := os.Getenv("AGENT_NET_NICE_HELPER")
	if role == "" {
		t.Skip("runs only as the child of TestTestRunChildRunsAtLowestPriority")
	}
	prio, err := lowprio.NiceOf(0)
	// The parent lowers the suite right after its start.
	for deadline := time.Now().Add(2 * time.Second); err == nil && prio != 19 && time.Now().Before(deadline); prio, err = lowprio.NiceOf(0) {
		time.Sleep(10 * time.Millisecond)
	}
	fmt.Printf("PRIORITY=%s:%d err=%v\n", role, prio, err)
	if role == "suite" {
		child := exec.Command(os.Args[0], "-test.run=^TestHelperPrintPriority$")
		child.Env = append(os.Environ(), "AGENT_NET_NICE_HELPER=child")
		child.Stdout = os.Stdout
		if err := child.Run(); err != nil {
			t.Fatal(err)
		}
	}
}
