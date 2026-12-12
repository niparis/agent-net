package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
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

func TestTestRunRecordCarriesWhatRan(t *testing.T) {
	started := time.Unix(1000, 0)
	rec := testRunRecord([]string{"suite-one", "--check", "two words"}, "/work", 3, started, 1500*time.Millisecond)
	if rec.Command != "suite-one --check two words" || rec.Cwd != "/work" || rec.ExitCode != 3 ||
		rec.DurationMS != 1500 || rec.StartedAt != 1000 {
		t.Fatalf("record = %+v", rec)
	}
}

func TestTestRunNotePrintsOnlyARefusal(t *testing.T) {
	if note := testRunNote(protocol.TestRunResult{Recorded: true}); note != "" {
		t.Errorf("a recorded run prints %q", note)
	}
	if note := testRunNote(protocol.TestRunResult{Note: protocol.TestRunNotClaimed}); note != "test-run: "+protocol.TestRunNotClaimed {
		t.Errorf("refusal note = %q", note)
	}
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
	code, err := runTestCommand(context.Background(), []string{"sh", "-c", script, "sh", pidFile}, 1, 250*time.Millisecond, &out, &out)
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

// A suite killed by a signal is 128 plus the signal, even when a child it
// left behind keeps the output open past WaitDelay.
func TestTestRunSignalKillReturns128PlusSignal(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	t.Setenv("AGENT_NET_TESTRUN_SIGNAL_HELPER", "1")
	t.Setenv("AGENT_NET_TESTRUN_SIGNAL_PID", pidFile)
	var out bytes.Buffer
	code, err := runTestCommand(context.Background(), []string{os.Args[0], "-test.run=^TestHelperSignalWithOpenChild$"}, 1, time.Minute, &out, &out)
	if err != nil {
		t.Fatal(err)
	}
	if code != 128+int(syscall.SIGKILL) {
		t.Fatalf("exit code %d, want %d; output %s", code, 128+int(syscall.SIGKILL), out.String())
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	syscall.Kill(pid, syscall.SIGKILL)
}

// TestHelperSignalWithOpenChild starts a child that keeps the output open,
// then kills itself with SIGKILL, the way a suite can die with a child behind.
func TestHelperSignalWithOpenChild(t *testing.T) {
	if os.Getenv("AGENT_NET_TESTRUN_SIGNAL_HELPER") != "1" {
		t.Skip("runs only as the child of TestTestRunSignalKillReturns128PlusSignal")
	}
	child := exec.Command(os.Args[0], "-test.run=^TestHelperHoldOutput$")
	child.Env = append(os.Environ(), "AGENT_NET_TESTRUN_HOLD_HELPER=1")
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	if path := os.Getenv("AGENT_NET_TESTRUN_SIGNAL_PID"); path != "" {
		if err := os.WriteFile(path, []byte(strconv.Itoa(child.Process.Pid)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	syscall.Kill(os.Getpid(), syscall.SIGKILL)
}

// TestHelperHoldOutput holds the inherited output open until it is killed.
func TestHelperHoldOutput(t *testing.T) {
	if os.Getenv("AGENT_NET_TESTRUN_HOLD_HELPER") != "1" {
		t.Skip("runs only as the child of TestHelperSignalWithOpenChild")
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM)
	<-stop
}

// The suite must run at the priority of the test runner, so a merger's suite
// is not starved behind the workers on the machine. The child is this test
// binary, which prints its own priority when the helper variable is set.
func TestTestRunKeepsNormalPriority(t *testing.T) {
	t.Setenv("AGENT_NET_NICE_HELPER", "1")
	own, err := syscall.Getpriority(syscall.PRIO_PROCESS, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code, err := runTestCommand(context.Background(), []string{os.Args[0], "-test.run=^TestHelperPrintPriority$"}, 1, time.Minute, &out, &out)
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 {
		t.Fatalf("helper exit code %d; output %s", code, out.String())
	}
	if want := fmt.Sprintf("PRIORITY=%d ", own); !strings.Contains(out.String(), want) {
		t.Fatalf("suite output %q, want %q: the suite must keep the runner's priority", out.String(), want)
	}
}

// TestHelperPrintPriority is the child of TestTestRunKeepsNormalPriority.
func TestHelperPrintPriority(t *testing.T) {
	if os.Getenv("AGENT_NET_NICE_HELPER") != "1" {
		t.Skip("runs only as the child of TestTestRunKeepsNormalPriority")
	}
	prio, err := syscall.Getpriority(syscall.PRIO_PROCESS, 0)
	fmt.Printf("PRIORITY=%d err=%v\n", prio, err)
}
