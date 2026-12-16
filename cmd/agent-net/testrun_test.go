package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/testsock"
)

// A suite gets the caller's environment and nothing else. The factory must
// not know a project's language or build tool, so it adds no variable.
func TestTestRunAddsNoEnvironment(t *testing.T) {
	t.Setenv("AGENT_NET_ENV_PROBE", "kept")
	var out bytes.Buffer
	code, err := runTestCommand(context.Background(), []string{os.Args[0], "-test.run=^TestHelperPrintEnvironment$"}, time.Minute, &out, &out)
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 {
		t.Fatalf("helper exit code %d; output %s", code, out.String())
	}
	child := map[string]string{}
	for _, line := range strings.Split(out.String(), "\n") {
		value, ok := strings.CutPrefix(line, "ENV\t")
		if !ok {
			continue
		}
		key, value, ok := strings.Cut(value, "=")
		if ok {
			child[key] = value
		}
	}
	parent := map[string]string{}
	for _, e := range os.Environ() {
		key, value, _ := strings.Cut(e, "=")
		parent[key] = value
	}
	for key, value := range child {
		if want, ok := parent[key]; !ok || want != value {
			t.Errorf("the suite has %s=%q, which the caller did not set to that", key, value)
		}
	}
	if child["AGENT_NET_ENV_PROBE"] != "kept" {
		t.Errorf("the suite lost the caller's AGENT_NET_ENV_PROBE: %v", child)
	}
}

// TestHelperPrintEnvironment is the child of TestTestRunAddsNoEnvironment.
func TestHelperPrintEnvironment(t *testing.T) {
	if os.Getenv("AGENT_NET_ENV_PROBE") != "kept" {
		t.Skip("runs only as the child of TestTestRunAddsNoEnvironment")
	}
	for _, e := range os.Environ() {
		fmt.Printf("ENV\t%s\n", e)
	}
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

// The suite's core count is a printed fact, not a variable agent-net injects.
func TestTestRunPrintsTheCoreBudget(t *testing.T) {
	testsock.Skip(t)
	sock := testsock.Path(t, "daemon.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go serveFakeTestSlot(ln)
	t.Setenv("AGENT_NET_SOCKET", sock)

	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = write
	t.Cleanup(func() { os.Stderr = old })
	err = cmdTestRun(context.Background(), []string{"--", "sh", "-c", "exit 0"})
	os.Stderr = old
	write.Close()
	out, _ := io.ReadAll(read)
	read.Close()
	if err != nil {
		t.Fatal(err)
	}
	if want := "test-run: you may use 3 cores on box, timeout 1m0s\n"; !strings.Contains(string(out), want) {
		t.Fatalf("test-run said %q, want %q", out, want)
	}
}

func serveFakeTestSlot(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			sc := bufio.NewScanner(c)
			for sc.Scan() {
				var req struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
				}
				if json.Unmarshal(sc.Bytes(), &req) != nil {
					return
				}
				var result any = map[string]any{}
				if req.Method == protocol.OpTestSlot {
					result = protocol.TestSlotResult{Admitted: true, Parallel: 3, Hostname: "box", TimeoutSeconds: 60}
				}
				line, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
				c.Write(append(line, '\n'))
			}
		}()
	}
}

func TestTestRunReturnsTheCommandExitCode(t *testing.T) {
	code, err := runTestCommand(context.Background(), []string{"sh", "-c", "exit 7"}, 5*time.Second, &bytes.Buffer{}, &bytes.Buffer{})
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
	code, err := runTestCommand(context.Background(), []string{"sh", "-c", script, "sh", pidFile}, 250*time.Millisecond, &out, &out)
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
	code, err := runTestCommand(context.Background(), []string{os.Args[0], "-test.run=^TestHelperSignalWithOpenChild$"}, time.Minute, &out, &out)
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
	code, err := runTestCommand(context.Background(), []string{os.Args[0], "-test.run=^TestHelperPrintPriority$"}, time.Minute, &out, &out)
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

func startRecordingSlotServer(t *testing.T, reject bool) (string, *[]string, *[]protocol.TestSlotRequest) {
	t.Helper()
	testsock.Skip(t)
	sock := testsock.Path(t, "daemon.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var mu sync.Mutex
	var methods []string
	var slots []protocol.TestSlotRequest
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					var req struct {
						ID     json.RawMessage `json:"id"`
						Method string          `json:"method"`
						Params json.RawMessage `json:"params"`
					}
					if json.Unmarshal(sc.Bytes(), &req) != nil {
						return
					}
					mu.Lock()
					methods = append(methods, req.Method)
					var result any = map[string]any{}
					if req.Method == protocol.OpTestSlot {
						var p protocol.TestSlotRequest
						_ = json.Unmarshal(req.Params, &p)
						slots = append(slots, p)
						if reject {
							result = protocol.TestSlotResult{Rejected: true, Reason: "machine lacks required tag \"tpu\""}
						} else {
							result = protocol.TestSlotResult{Admitted: true, Parallel: 2, Hostname: "box", TimeoutSeconds: 60, Class: p.Class}
						}
					}
					mu.Unlock()
					line, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
					c.Write(append(line, '\n'))
				}
			}()
		}
	}()
	return sock, &methods, &slots
}

func TestRunSlotFlagsAndRequests(t *testing.T) {
	sock, methods, slots := startRecordingSlotServer(t, false)
	t.Setenv("AGENT_NET_SOCKET", sock)

	if err := cmdRunSlot(context.Background(), []string{"--class", "gate", "--requires", "gpu, linux", "--timeout", "30s", "--", "sh", "-c", "exit 0"}); err != nil {
		t.Fatalf("run-slot gate: %v", err)
	}
	if err := cmdRunSlot(context.Background(), []string{"--", "sh", "-c", "exit 0"}); err != nil {
		t.Fatalf("run-slot default: %v", err)
	}
	if len(*slots) != 2 {
		t.Fatalf("slot requests = %d, want 2", len(*slots))
	}
	if (*slots)[0].Class != protocol.SlotClassGate || !reflect.DeepEqual((*slots)[0].Requires, []string{"gpu", "linux"}) {
		t.Fatalf("first slot req = %+v", (*slots)[0])
	}
	if (*slots)[1].Class != protocol.SlotClassHeavy || len((*slots)[1].Requires) != 0 {
		t.Fatalf("second slot req = %+v", (*slots)[1])
	}
	for _, m := range *methods {
		if m == protocol.OpTestRun {
			t.Fatalf("run-slot must not call %s", protocol.OpTestRun)
		}
	}
	if err := cmdRunSlot(context.Background(), []string{"--class", "bogus", "--", "sh", "-c", "exit 0"}); err == nil {
		t.Fatal("expected error for invalid --class")
	}

	rejSock, _, rejSlots := startRecordingSlotServer(t, true)
	t.Setenv("AGENT_NET_SOCKET", rejSock)
	if err := cmdRunSlot(context.Background(), []string{"--requires", "tpu", "--", "sh", "-c", "exit 0"}); err == nil {
		t.Fatal("expected error when slot is rejected")
	}
	if len(*rejSlots) != 1 {
		t.Fatalf("rejected slot polled %d times, want 1", len(*rejSlots))
	}
}

func TestTestRunSendsGateClass(t *testing.T) {
	sock, methods, slots := startRecordingSlotServer(t, false)
	t.Setenv("AGENT_NET_SOCKET", sock)
	if err := cmdTestRun(context.Background(), []string{"--", "sh", "-c", "exit 0"}); err != nil {
		t.Fatalf("test-run: %v", err)
	}
	if len(*slots) != 1 || (*slots)[0].Class != protocol.SlotClassGate {
		t.Fatalf("test-run slot req = %+v, want Class=%q", *slots, protocol.SlotClassGate)
	}
	var sawRecord bool
	for _, m := range *methods {
		if m == protocol.OpTestRun {
			sawRecord = true
		}
	}
	if !sawRecord {
		t.Fatalf("test-run did not call %s: %v", protocol.OpTestRun, *methods)
	}
}
