package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// hungClaudeStop is a live Claude CTO job on a daemon without a socket. Its
// `claude stop` does not answer until the test releases it, as a wedged Claude
// service does.
type hungClaudeStop struct {
	d        *Daemon
	child    *exec.Cmd
	reaped   chan struct{}
	base     string
	entered  string
	cat      string
	finished string
	release  string
	gate     string
	finish   string
	// releaseFile keeps the write end of the release pipe open. The fake opens
	// its read end before announcing entry, so closing this file releases it
	// even if the test process dies.
	releaseFile *os.File
	gateFile    *os.File
	finishFile  *os.File
	processes   string
	stops       string
}

func newHungClaudeStop(t *testing.T) *hungClaudeStop {
	t.Helper()
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	d := newCTOStateTestDaemon(t, func(*Daemon) {})
	latest := d.cfg.testGatewayCall
	d.cfg.testGatewayCall = func(ctx context.Context, typ string, params any) (json.RawMessage, bool, error) {
		if res, handled, err := latest(ctx, typ, params); handled {
			return res, true, err
		}
		return nil, true, errors.New("no gateway in this test")
	}
	base := t.TempDir()
	d.cfg.StateDir = filepath.Join(base, "state")
	d.cfg.ClaudeSessionsDir = filepath.Join(base, "claude", "sessions")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	d.ctoCtx = ctx
	f := &hungClaudeStop{
		d:         d,
		reaped:    make(chan struct{}),
		base:      base,
		entered:   filepath.Join(base, "entered"),
		cat:       filepath.Join(base, "cat-started"),
		finished:  filepath.Join(base, "finished"),
		release:   filepath.Join(base, "release"),
		gate:      filepath.Join(base, "gate"),
		finish:    filepath.Join(base, "finish"),
		processes: filepath.Join(base, "processes.log"),
		stops:     filepath.Join(base, "stops.log"),
	}
	bin := filepath.Join(base, "bin", "claude")
	if err := os.MkdirAll(filepath.Dir(bin), 0o700); err != nil {
		t.Fatal(err)
	}
	// The stop reads a pipe and gets EOF when the test closes its write end.
	if err := syscall.Mkfifo(f.release, 0o600); err != nil {
		t.Fatal(err)
	}
	// The gate lets the test close release before the fake reaches cat.
	if err := syscall.Mkfifo(f.gate, 0o600); err != nil {
		t.Fatal(err)
	}
	// The finish gate holds the fake alive until cleanup has observed its exit.
	if err := syscall.Mkfifo(f.finish, 0o600); err != nil {
		t.Fatal(err)
	}
	releaseFile, err := os.OpenFile(f.release, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.releaseFile = releaseFile
	gateFile, err := os.OpenFile(f.gate, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.gateFile = gateFile
	finishFile, err := os.OpenFile(f.finish, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.finishFile = finishFile
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = stop ]; then\n  echo \"$$\" >> %q\n  echo \"$2\" >> %q\n  exec 3< %q\n  exec 4< %q\n  exec 5< %q\n  touch %q\n  read -r _ <&4\n  touch %q\n  cat <&3 >/dev/null\n  read -r _ <&5\n  echo \"$$\" >> %q\nfi\n", f.processes, f.stops, f.release, f.gate, f.finish, f.entered, f.cat, f.finished)
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	d.cfg.HarnessPaths = map[string]string{"claude": bin}

	f.child = exec.Command("sleep", "60")
	if err := f.child.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = f.child.Wait(); close(f.reaped) }()
	// Cleanups run last first. The fake is released and checked gone before the
	// folder that holds its script is removed.
	t.Cleanup(func() {
		f.releaseStop()
		f.waitStopFinished(t)
		f.assertNoStopProcess(t)
	})
	t.Cleanup(func() {
		_ = f.child.Process.Kill()
		<-f.reaped
	})
	token, alive := procToken(f.child.Process.Pid)
	if !alive {
		t.Fatal("the fake Claude job is not alive")
	}
	// The session file makes the job findable by an adoption, as Claude Code's
	// own file does.
	ctoDir := filepath.Join(d.cfg.StateDir, "cto", "claude")
	if err := os.MkdirAll(ctoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(d.cfg.ClaudeSessionsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sf, _ := json.Marshal(map[string]any{"pid": f.child.Process.Pid, "sessionId": "ses_hung", "jobId": "job_hung", "kind": "bg", "name": "agent-net-cto", "cwd": ctoDir})
	if err := os.WriteFile(filepath.Join(d.cfg.ClaudeSessionsDir, fmt.Sprintf("%d.json", f.child.Process.Pid)), sf, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.setCTOConversation("claude", "ses_hung"); err != nil {
		t.Fatal(err)
	}
	d.cto.mu.Lock()
	d.claudeCTO.ref, d.claudeCTO.model, d.claudeCTO.token = "job_hung", "fixture-model", token
	d.claudeCTO.setSession("ses_hung")
	d.claudeCTO.root.Store(&claudeRoleRoot{pid: f.child.Process.Pid, token: token})
	d.cto.mu.Unlock()
	return f
}

// waitStopEntered waits until a stop is inside the hung `claude stop`.
func (f *hungClaudeStop) waitStopEntered(t *testing.T) {
	t.Helper()
	eventually(t, "a stop inside claude stop", func() bool {
		_, err := os.Stat(f.entered)
		return err == nil
	})
}

func (f *hungClaudeStop) waitStopFinished(t *testing.T) {
	t.Helper()
	if f.finishFile != nil {
		_, _ = f.finishFile.Write([]byte("release\n"))
		_ = f.finishFile.Close()
		f.finishFile = nil
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if f.stopProcessesFinished() {
			return
		}
		if time.Now().After(deadline) {
			t.Error("the fake claude stop did not finish after release")
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *hungClaudeStop) stopProcessesFinished() bool {
	started, _ := os.ReadFile(f.processes)
	finished, _ := os.ReadFile(f.finished)
	finishedPIDs := map[string]bool{}
	for _, pid := range strings.Fields(string(finished)) {
		finishedPIDs[pid] = true
	}
	for _, pid := range strings.Fields(string(started)) {
		if !finishedPIDs[pid] {
			return false
		}
	}
	return true
}

// releaseStop lets the hung `claude stop` answer, as a wedged service that
// recovers does. Closing the only write end also ends the fake if the test
// process is killed.
func (f *hungClaudeStop) releaseStop() {
	if f.releaseFile != nil {
		_ = f.releaseFile.Close()
		f.releaseFile = nil
	}
	if f.gateFile != nil {
		_, _ = f.gateFile.Write([]byte("release\n"))
		_ = f.gateFile.Close()
		f.gateFile = nil
	}
}

// assertNoStopProcess waits for its fake stop processes to exit, then kills any
// that remain. Cleanup runs before the test folder is removed.
func (f *hungClaudeStop) assertNoStopProcess(t *testing.T) {
	t.Helper()
	left := func() []int {
		var pids []int
		for _, pid := range processList() {
			if pid <= 1 || pid == os.Getpid() {
				continue
			}
			for _, a := range processArgs(pid) {
				if a == f.base || strings.HasPrefix(a, f.base+string(filepath.Separator)) {
					pids = append(pids, pid)
					break
				}
			}
		}
		return pids
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		pids := left()
		if len(pids) == 0 {
			return
		}
		if time.Now().After(deadline) {
			for _, pid := range pids {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
			reapDeadline := time.Now().Add(2 * time.Second)
			for {
				remaining := left()
				if len(remaining) == 0 {
					return
				}
				if time.Now().After(reapDeadline) {
					t.Errorf("processes still ran a fake from the test folder after SIGKILL: %v (still alive: %v)", pids, remaining)
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// crashStopHangs ends the job's process, so the crash monitor stops the CTO,
// and waits until that stop hangs in `claude stop`.
func (f *hungClaudeStop) crashStopHangs(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	d := f.d
	d.cto.mu.Lock()
	root := d.claudeCTO.root.Load()
	d.cto.mu.Unlock()
	go d.monitorClaudeCTO(ctx, "job_hung", root.pid, root.token)
	_ = f.child.Process.Kill()
	<-f.reaped
	f.waitStopEntered(t)
}

// stopCalls is the job ids `claude stop` was called with.
func (f *hungClaudeStop) stopCalls() []string {
	raw, _ := os.ReadFile(f.stops)
	return strings.Fields(string(raw))
}

// assertStopped checks that the run is gone from memory and its process is
// gone, and that `claude stop` ran once for it.
func (f *hungClaudeStop) assertStopped(t *testing.T) {
	t.Helper()
	d := f.d
	d.cto.mu.Lock()
	ref, session, root := d.claudeCTO.ref, d.claudeCTO.sessionID(), d.claudeCTO.root.Load()
	d.cto.mu.Unlock()
	if ref != "" || session != "" || root != nil {
		t.Fatalf("after the stop: ref %q session %q root %v, want none", ref, session, root)
	}
	select {
	case <-f.reaped:
	case <-time.After(5 * time.Second):
		t.Fatal("the stopped job's process is still alive")
	}
	if calls := f.stopCalls(); len(calls) != 1 || calls[0] != "job_hung" {
		t.Fatalf("claude stop calls = %v, want [job_hung]", calls)
	}
}

func TestCTOOwnerStopDoesNotWaitForAHungClaudeStop(t *testing.T) {
	f := newHungClaudeStop(t)
	f.crashStopHangs(t)
	waitWithin(t, "owner stop during a hung claude stop", func() {
		if _, err := f.d.stopCTOSession(context.Background()); err != nil {
			t.Error(err)
		}
	})
}

func TestCTOResetDoesNotWaitForAHungClaudeStop(t *testing.T) {
	f := newHungClaudeStop(t)
	f.crashStopHangs(t)
	waitWithin(t, "new conversation during a hung claude stop", func() {
		if _, err := (claudeCTOHarness{}).newConversation(context.Background(), f.d); err != nil {
			t.Error(err)
		}
	})
}

func TestHungClaudeStopCanReleaseBeforeCatStarts(t *testing.T) {
	f := newHungClaudeStop(t)
	f.crashStopHangs(t)
	f.releaseStop()
	eventually(t, "fake stop reaches cat after release", func() bool {
		_, err := os.Stat(f.cat)
		return err == nil
	})
	if f.stopProcessesFinished() {
		t.Fatal("the fake stop ended before the finish barrier was released")
	}
	f.waitStopFinished(t)
	if !f.stopProcessesFinished() {
		t.Fatal("the fake stop remained after the finish barrier was released")
	}
	f.assertNoStopProcess(t)
}

func TestHungClaudeStopCleanupReapsResidualProcess(t *testing.T) {
	f := newHungClaudeStop(t)
	hold := filepath.Join(f.base, "hold")
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sleep", "60")
	cmd.Args = []string{hold, "60"}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	reaped := make(chan struct{})
	go func() { _ = cmd.Wait(); close(reaped) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-reaped
	})
	isReaped := func() bool {
		select {
		case <-reaped:
			return true
		default:
			return false
		}
	}
	oldList, oldArgs := processList, processArgs
	processList = func() []int {
		if isReaped() {
			return nil
		}
		return []int{cmd.Process.Pid}
	}
	processArgs = func(pid int) []string {
		if pid == cmd.Process.Pid && !isReaped() {
			return []string{hold}
		}
		return oldArgs(pid)
	}
	t.Cleanup(func() { processList, processArgs = oldList, oldArgs })
	eventually(t, "a process using the fake folder", func() bool {
		for _, arg := range processArgs(cmd.Process.Pid) {
			if arg == hold {
				return true
			}
		}
		return false
	})
	f.releaseStop()
	f.assertNoStopProcess(t)
	select {
	case <-reaped:
	case <-time.After(2 * time.Second):
		t.Fatal("the residual process was not reaped")
	}
}

func TestCTOHandoverDoesNotWaitForAHungClaudeStop(t *testing.T) {
	f := newHungClaudeStop(t)
	f.crashStopHangs(t)
	waitWithin(t, "handover during a hung claude stop", func() {
		if err := f.d.ctoHandover(context.Background(), "claude", "opencode", true, false); err != nil {
			t.Error(err)
		}
	})
}

// While the owner stop waits for `claude stop`, the job is still alive and its
// session file is still there. An adoption (a CTO MCP child saying hello) must
// not bind that job again, and the stop must end the job.
func TestCTOStopDuringSlowStopLeavesNoHalfStoppedRun(t *testing.T) {
	f := newHungClaudeStop(t)
	d := f.d
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_, _ = d.stopCTOSession(context.Background())
	}()
	f.waitStopEntered(t)
	waitWithin(t, "adoption during a slow owner stop", func() {
		if d.adoptLiveClaudeCTO() {
			t.Error("an adoption bound the job that the owner stop is ending")
		}
	})
	waitWithin(t, "presence during a slow owner stop", func() {
		if d.ctoRunning() {
			t.Error("presence says the CTO runs while the owner stops it")
		}
	})
	f.releaseStop()
	<-stopped
	f.assertStopped(t)
}

// A new conversation ends the run with the same stop. During it the job may
// not be adopted, and after it the stored conversation is empty.
func TestCTOStopDuringSlowResetLeavesNoHalfStoppedRun(t *testing.T) {
	f := newHungClaudeStop(t)
	d := f.d
	reset := make(chan error, 1)
	go func() {
		_, err := (claudeCTOHarness{}).newConversation(context.Background(), d)
		reset <- err
	}()
	f.waitStopEntered(t)
	waitWithin(t, "adoption during a slow reset", func() {
		if d.adoptLiveClaudeCTO() {
			t.Error("an adoption bound the job that the reset is ending")
		}
	})
	f.releaseStop()
	if err := <-reset; err != nil {
		t.Fatal(err)
	}
	f.assertStopped(t)
	if id, err := d.claudeCTOSession(); err != nil || id != "" {
		t.Fatalf("stored conversation after the reset = %q, %v; want empty", id, err)
	}
}
