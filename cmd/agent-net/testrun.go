package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/niparis/agent-net/internal/client"
	"github.com/niparis/agent-net/internal/protocol"
)

// test-run runs one local test suite through the machine's admission. The
// merger uses it for every suite: the daemon grants one suite at a time per
// machine, and the suite is told the free core count as its budget and gets
// the wall-clock timeout from merger.test_timeout. It runs at normal priority.

// testRunTimeoutExit is the exit code when the timeout killed the suite.
const testRunTimeoutExit = 124

// testSlotPoll is how often a queued suite asks the daemon again.
var testSlotPoll = 2 * time.Second

// daemonRedialEvery is how often test-run tries the daemon again after the
// connection broke, for example while an upgrade restarts it.
var daemonRedialEvery = time.Second

// daemonRedialFor is how long test-run keeps trying to reach a daemon that
// went away. An upgrade restart takes seconds; this covers a slow one.
var daemonRedialFor = 5 * time.Minute

// exitCodeError makes the process exit with a command's own exit code.
type exitCodeError struct{ code int }

func (e exitCodeError) Error() string { return fmt.Sprintf("exit code %d", e.code) }

type slotRunOpts struct {
	label    string
	class    string
	requires []string
	timeout  time.Duration
	argv     []string
	record   bool
}

func parseRequiresTags(raw string) []string {
	if raw == "" {
		return nil
	}
	var tags []string
	for part := range strings.SplitSeq(raw, ",") {
		if t := strings.TrimSpace(part); t != "" {
			tags = append(tags, t)
		}
	}
	return tags
}

func cmdTestRun(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("test-run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	timeout := fs.Duration("timeout", 0, "wall-clock limit (default: merger.test_timeout)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	argv := fs.Args()
	if len(argv) == 0 {
		return errors.New("usage: agent-net test-run [--timeout D] -- <command...>")
	}
	return runWithSlot(ctx, slotRunOpts{
		label:   "test-run",
		class:   protocol.SlotClassGate,
		timeout: *timeout,
		argv:    argv,
		record:  true,
	})
}

func cmdRunSlot(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run-slot", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	class := fs.String("class", protocol.SlotClassHeavy, "slot class: gate or heavy")
	requires := fs.String("requires", "", "comma-separated required machine tags")
	timeout := fs.Duration("timeout", 0, "wall-clock limit (default: merger.test_timeout)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *class != protocol.SlotClassGate && *class != protocol.SlotClassHeavy {
		return fmt.Errorf("run-slot: invalid --class %q (want gate or heavy)", *class)
	}
	argv := fs.Args()
	if len(argv) == 0 {
		return errors.New("usage: agent-net run-slot [--class gate|heavy] [--requires tag1,tag2] [--timeout D] -- <command...>")
	}
	return runWithSlot(ctx, slotRunOpts{
		label:    "run-slot",
		class:    *class,
		requires: parseRequiresTags(*requires),
		timeout:  *timeout,
		argv:     argv,
		record:   false,
	})
}

// slotLink is test-run's connection to the daemon. The daemon restarts for an
// upgrade, often several times an hour, and a suite must not be lost to it:
// when the connection breaks the link dials again and the caller asks again.
type slotLink struct {
	mu sync.Mutex
	cl *client.Client
}

func (l *slotLink) current() *client.Client {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cl
}

func (l *slotLink) close() {
	if cl := l.current(); cl != nil {
		cl.Close()
	}
}

// redial replaces the connection bad with a new one, unless another caller
// already did. It tries until the daemon answers, for at most daemonRedialFor.
func (l *slotLink) redial(ctx context.Context, bad *client.Client) error {
	deadline := time.Now().Add(daemonRedialFor)
	for {
		l.mu.Lock()
		if l.cl != bad {
			l.mu.Unlock()
			return nil
		}
		l.mu.Unlock()
		cl, err := dialCLI(ctx)
		if err == nil {
			l.mu.Lock()
			if l.cl == bad {
				l.cl = cl
				l.mu.Unlock()
				bad.Close()
			} else {
				l.mu.Unlock()
				cl.Close()
			}
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(daemonRedialEvery):
		}
	}
}

// call makes one request. When the connection broke, it dials again and
// builds the request again: what the daemon must be told after a restart can
// differ from the first ask.
func (l *slotLink) call(ctx context.Context, method string, params func() any) (json.RawMessage, error) {
	for {
		cl := l.current()
		raw, err := cl.Call(ctx, method, params())
		if !client.IsConnError(err) {
			return raw, err
		}
		if rerr := l.redial(ctx, cl); rerr != nil {
			return nil, rerr
		}
	}
}

// keepSlot gives the suite its slot back after a daemon restart. The slot
// lives on the connection, so the new daemon knows nothing of the suite that
// runs. Asking again with Resume makes it hold the slot for the suite, so the
// next suite waits for it, as it did before the restart. It returns when ctx
// ends, which is when the suite does.
func (l *slotLink) keepSlot(ctx context.Context, req protocol.TestSlotRequest, slot protocol.TestSlotResult, label string) {
	req.Class, req.Resume, req.Parallel = slot.Class, true, slot.Parallel
	for {
		cl := l.current()
		select {
		case <-ctx.Done():
			return
		case <-cl.Done():
		}
		if err := l.redial(ctx, cl); err != nil {
			if ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "%s: the daemon is gone and the suite keeps running without its slot: %v\n", label, err)
			}
			return
		}
		raw, err := l.current().Call(ctx, protocol.OpTestSlot, req)
		if client.IsConnError(err) {
			continue // it broke again; wait for the next restart
		}
		var answer protocol.TestSlotResult
		if err != nil || json.Unmarshal(raw, &answer) != nil || !answer.Admitted {
			fmt.Fprintf(os.Stderr, "%s: the restarted daemon did not hand the suite its slot back; the suite keeps running\n", label)
			continue
		}
		fmt.Fprintf(os.Stderr, "%s: the daemon restarted; the suite keeps its slot\n", label)
	}
}

func runWithSlot(ctx context.Context, opts slotRunOpts) error {
	cl, err := dialCLI(ctx)
	if err != nil {
		return err
	}
	link := &slotLink{cl: cl}
	defer link.close()
	cwd, _ := os.Getwd()

	poll := time.NewTicker(testSlotPoll)
	defer poll.Stop()
	var slot protocol.TestSlotResult
	last := 0
	req := protocol.TestSlotRequest{Cwd: cwd, Class: opts.class, Requires: opts.requires}
	for {
		raw, err := link.call(ctx, protocol.OpTestSlot, func() any { return req })
		if err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &slot); err != nil {
			return err
		}
		if slot.Rejected {
			return fmt.Errorf("%s: %s", opts.label, slot.Reason)
		}
		if slot.Admitted {
			break
		}
		if slot.Position != last {
			last = slot.Position
			fmt.Fprintf(os.Stderr, "%s: waiting for the test slot on %s, position %d: %s\n", opts.label, slot.Hostname, slot.Position, slot.Reason)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-poll.C:
		}
	}

	wait := opts.timeout
	if wait <= 0 {
		wait = time.Duration(slot.TimeoutSeconds) * time.Second
	}
	if wait <= 0 {
		wait = 90 * time.Minute
	}
	fmt.Fprintf(os.Stderr, "%s: you may use %d cores on %s, timeout %s\n", opts.label, slot.Parallel, slot.Hostname, wait)
	started := time.Now()
	keepCtx, stopKeeping := context.WithCancel(ctx)
	var kept sync.WaitGroup
	kept.Add(1)
	go func() {
		defer kept.Done()
		link.keepSlot(keepCtx, req, slot, opts.label)
	}()
	code, err := runTestCommand(ctx, opts.argv, wait, os.Stdout, os.Stderr)
	stopKeeping()
	kept.Wait()
	if err != nil {
		return fmt.Errorf("cannot run %s: %w", opts.argv[0], err)
	}
	if opts.record {
		record := testRunRecord(opts.argv, cwd, code, started, time.Since(started))
		raw, err := link.call(ctx, protocol.OpTestRun, func() any { return record })
		if err != nil {
			fmt.Fprintf(os.Stderr, "test-run: the run was not recorded: %v\n", err)
		} else {
			var result protocol.TestRunResult
			if len(raw) > 0 && json.Unmarshal(raw, &result) == nil {
				if note := testRunNote(result); note != "" {
					fmt.Fprintln(os.Stderr, note)
				}
			}
		}
	}
	if code == testRunTimeoutExit {
		fmt.Fprintf(os.Stderr, "%s: killed the process group after %s\n", opts.label, wait)
	}
	if code != 0 {
		return exitCodeError{code: code}
	}
	return nil
}

// testRunRecord is what test-run sends to the daemon after a suite ends.
func testRunRecord(argv []string, cwd string, code int, started time.Time, elapsed time.Duration) protocol.TestRun {
	return protocol.TestRun{Command: strings.Join(argv, " "), Cwd: cwd, ExitCode: code,
		DurationMS: elapsed.Milliseconds(), StartedAt: started.Unix()}
}

// testRunNote is the line test-run prints when the gateway kept no record.
func testRunNote(result protocol.TestRunResult) string {
	if result.Note == "" {
		return ""
	}
	return "test-run: " + result.Note
}

// runTestCommand runs argv in its own process group, with the caller's
// environment, and kills the whole group at the timeout.
// It returns the command's exit code, or testRunTimeoutExit when the timeout
// fired. An error means the command could not be started.
func runTestCommand(parent context.Context, argv []string, timeout time.Duration, stdout, stderr io.Writer) (int, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return nil
	}
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return 1, err
	}

	err := cmd.Wait()
	if err == nil {
		return 0, nil
	}
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil {
		// A child the suite left behind held the output open. The suite's
		// own status still stands; a signal is 128 plus the signal, never -1.
		if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal()), nil
		}
		code := cmd.ProcessState.ExitCode()
		if code < 0 {
			code = 1
		}
		return code, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && ctx.Err() != context.DeadlineExceeded {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal()), nil
		}
		return exitErr.ExitCode(), nil
	}
	if ctx.Err() == context.DeadlineExceeded {
		return testRunTimeoutExit, nil
	}
	return 1, err
}
