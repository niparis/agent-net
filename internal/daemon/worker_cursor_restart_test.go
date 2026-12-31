package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// startCursorGatedNode starts a worker node whose fake cursor-agent emits init
// and assistant events, writes its PID to dir/cursor.pid, waits until
// dir/release exists (or up to 30s), then emits a result event with usage
// counts and exits. Each invocation appends its argv to dir/args.jsonl.
func startCursorGatedNode(t *testing.T, set WorkerSettings) (*testGateway, *workerNode, string) {
	t.Helper()
	dir := t.TempDir()
	argsLog := filepath.Join(dir, "args.jsonl")
	pidFile := filepath.Join(dir, "cursor.pid")
	releaseFile := filepath.Join(dir, "release")
	bin := filepath.Join(dir, "cursor-agent")
	script := `#!/bin/sh
echo $$ > ` + shellQuote(pidFile+".tmp") + `
python3 - ` + shellQuote(argsLog) + ` ` + shellQuote(pidFile) + ` ` + shellQuote(releaseFile) + ` "$@" <<'PY'
import json, os, sys, time

args_file, pid_file, release_file = sys.argv[1], sys.argv[2], sys.argv[3]
args = sys.argv[4:]
with open(args_file, "a") as f:
    f.write(json.dumps(args) + "\n")
resumed = "--resume" in args
if resumed:
    sid = args[args.index("--resume") + 1]
    msg = "Resumed cursor task done.\ncomplete: yes"
else:
    sid = "conv-cursor-restart-1"
    msg = "First cursor task done.\ncomplete: yes"
print(json.dumps({"type": "system", "subtype": "init", "session_id": sid}), flush=True)
print(json.dumps({"type": "assistant", "session_id": sid, "message": {"content": [{"type": "text", "text": "Working"}]}}), flush=True)
os.replace(pid_file + ".tmp", pid_file)
if not resumed:
    deadline = time.time() + 30.0
    while not os.path.exists(release_file) and time.time() < deadline:
        time.sleep(0.05)
print(json.dumps({
    "type": "result",
    "subtype": "success",
    "is_error": False,
    "session_id": sid,
    "result": msg,
    "usage": {"inputTokens": 400, "outputTokens": 110, "cacheReadTokens": 80, "cacheWriteTokens": 15},
}), flush=True)
PY
`
	writeExecutable(t, bin, script)
	t.Cleanup(func() {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	g := startGateway(t, t.TempDir(), "")
	set.StartTimeout = scaled(20 * time.Second)
	set.Idle = 10 * time.Minute
	set.IdleNotice = 10 * time.Minute
	w := startWorkerNodeWithDetect(t, g, set, cursorInventory, func(c *Config) {
		c.HarnessPaths = map[string]string{"cursor": bin}
	})
	w.register(t, newRepo(t, "shop"))
	return g, w, dir
}

func waitCursorPID(t *testing.T, dir string) int {
	t.Helper()
	pidFile := filepath.Join(dir, "cursor.pid")
	var pid int
	eventually(t, "fake cursor-agent pid written", func() bool {
		raw, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		v, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil || v <= 0 {
			return false
		}
		pid = v
		return true
	})
	return pid
}

func readCursorArgInvocations(t *testing.T, dir string) [][]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "args.jsonl"))
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	out := make([][]string, 0, len(lines))
	for _, line := range lines {
		var args []string
		if err := json.Unmarshal([]byte(line), &args); err != nil {
			t.Fatalf("parse args line %q: %v", line, err)
		}
		out = append(out, args)
	}
	return out
}

// Stopping the daemon while a cursor turn is still running must return quickly
// instead of waiting for cursor-agent to exit (which caused the 90s systemd
// stop timeout).
func TestCursorDaemonStopsQuicklyDuringTurn(t *testing.T) {
	_, w, dir := startCursorGatedNode(t, shortSet)
	w.mustStart(t, protocol.WorkerStartRequest{
		Project:   "shop",
		Harness:   "cursor",
		Model:     "fake-cursor-model",
		Task:      "Long cursor work",
		Isolation: protocol.IsolationWorktree,
	})
	pid := waitCursorPID(t, dir)
	if !alive(pid) {
		t.Fatalf("cursor-agent pid %d should be alive before Stop", pid)
	}
	start := time.Now()
	w.d.Stop()
	elapsed := time.Since(start)
	if elapsed > 5*time.Second {
		t.Fatalf("daemon Stop blocked for %s while cursor turn ran (want <= 5s)", elapsed)
	}
	if !alive(pid) {
		t.Fatalf("cursor-agent pid %d should outlive daemon Stop", pid)
	}
}

// Mid-turn daemon restart: after restart the gateway must show the cursor
// session online, busy and with its real PID; when the turn finishes it sends
// exactly one hand-back; a follow-up resumes with --resume and the same
// conversation id.
func TestCursorWorkerMidTurnRestart(t *testing.T) {
	g, w, dir := startCursorGatedNode(t, shortSet)
	res := w.mustStart(t, protocol.WorkerStartRequest{
		Project:   "shop",
		Harness:   "cursor",
		Model:     "fake-cursor-model",
		Task:      "Mid-turn restart work",
		Isolation: protocol.IsolationWorktree,
	})
	pid := waitCursorPID(t, dir)
	wk := w.d.workerBySession(res.SessionID)
	if wk == nil {
		t.Fatal("worker missing before restart")
	}
	owner := wk.owner

	stopStart := time.Now()
	w.d.Stop()
	if elapsed := time.Since(stopStart); elapsed > 5*time.Second {
		t.Fatalf("daemon Stop blocked for %s while cursor turn ran (want <= 5s)", elapsed)
	}
	if !alive(pid) {
		t.Fatalf("cursor-agent pid %d died during Stop", pid)
	}

	w.node.startAgain()
	w.cli = cliClient(t, w.node)
	eventually(t, "daemon reconnected to gateway", w.d.Connected)

	eventuallyDetail(t, "gateway shows adopted cursor session online, busy and with real pid", func() string {
		a, ok, err := g.gw.Store().Agent(res.SessionID)
		if err != nil || !ok {
			return "missing"
		}
		return "online=" + strconv.FormatBool(a.Online) + " status=" + a.Status + " pid=" + strconv.Itoa(a.PID)
	}, func() bool {
		a, ok, err := g.gw.Store().Agent(res.SessionID)
		return err == nil && ok && a.Online && a.Status == "busy" && a.PID == pid
	})

	if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	n := w.waitNotice(t, 1)[0]
	for _, want := range []string{"status: done", "First cursor task done.", "400 in, 110 out, 80 cache read, 15 cache write"} {
		if !strings.Contains(n.Body, want) {
			t.Errorf("hand-back notice lacks %q:\n%s", want, n.Body)
		}
	}
	eventually(t, "cursor worker ended after hand-back", func() bool {
		return w.d.workerBySession(res.SessionID) == nil
	})

	// A second restart must not emit a duplicate notice.
	w.node.restart()
	w.cli = cliClient(t, w.node)
	if ns := w.notices(t); len(ns) != 1 {
		t.Fatalf("expected 1 notice after second restart, got %d: %+v", len(ns), ns)
	}

	// Follow-up message resumes the same conversation with --resume.
	if _, err := w.d.resumeWorkerSession(context.Background(), res.SessionID, owner, false); err != nil {
		t.Fatalf("resumeWorkerSession: %v", err)
	}
	ls := w.d.sessionByID(res.SessionID)
	if ls == nil {
		t.Fatalf("resumed cursor session %s not found", res.SessionID)
	}
	msg := protocol.Message{
		From:        owner,
		To:          res.SessionID,
		Body:        "Continue cursor work",
		FromHarness: "claude",
	}
	if got := w.d.deliverTo(context.Background(), ls, msg); !got.Delivered {
		t.Fatalf("deliverTo follow-up = %+v, want Delivered=true", got)
	}
	n2 := w.waitNotice(t, 2)[1]
	if !strings.Contains(n2.Body, "Resumed cursor task done.") {
		t.Errorf("follow-up notice lacks resumed report:\n%s", n2.Body)
	}
	invocations := readCursorArgInvocations(t, dir)
	if len(invocations) != 2 {
		t.Fatalf("expected 2 cursor-agent invocations, got %d: %v", len(invocations), invocations)
	}
	i := slices.Index(invocations[1], "--resume")
	if i < 0 || i+1 >= len(invocations[1]) || invocations[1][i+1] != "conv-cursor-restart-1" {
		t.Errorf("second args %v do not pass --resume conv-cursor-restart-1", invocations[1])
	}
}

// Turn ends while the daemon is down: after restart the new daemon recovers the
// result from disk and sends exactly one hand-back instead of losing the
// worker, and a follow-up still resumes with --resume.
func TestCursorWorkerTurnEndsWhileDaemonDown(t *testing.T) {
	_, w, dir := startCursorGatedNode(t, shortSet)
	res := w.mustStart(t, protocol.WorkerStartRequest{
		Project:   "shop",
		Harness:   "cursor",
		Model:     "fake-cursor-model",
		Task:      "Finish while daemon down",
		Isolation: protocol.IsolationWorktree,
	})
	pid := waitCursorPID(t, dir)
	wk := w.d.workerBySession(res.SessionID)
	if wk == nil {
		t.Fatal("worker missing before stop")
	}
	owner := wk.owner

	stopStart := time.Now()
	w.d.Stop()
	if elapsed := time.Since(stopStart); elapsed > 5*time.Second {
		t.Fatalf("daemon Stop blocked for %s while cursor turn ran (want <= 5s)", elapsed)
	}

	if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "fake cursor-agent exited while daemon down", func() bool {
		return !alive(pid)
	})

	w.node.startAgain()
	w.cli = cliClient(t, w.node)
	eventually(t, "daemon reconnected to gateway", w.d.Connected)

	n := w.waitNotice(t, 1)[0]
	for _, want := range []string{"status: done", "First cursor task done.", "400 in, 110 out, 80 cache read, 15 cache write"} {
		if !strings.Contains(n.Body, want) {
			t.Errorf("hand-back notice lacks %q:\n%s", want, n.Body)
		}
	}
	eventually(t, "cursor worker ended after recovered hand-back", func() bool {
		return w.d.workerBySession(res.SessionID) == nil
	})

	// Follow-up message resumes the same conversation with --resume.
	if _, err := w.d.resumeWorkerSession(context.Background(), res.SessionID, owner, false); err != nil {
		t.Fatalf("resumeWorkerSession: %v", err)
	}
	ls := w.d.sessionByID(res.SessionID)
	if ls == nil {
		t.Fatalf("resumed cursor session %s not found", res.SessionID)
	}
	msg := protocol.Message{
		From:        owner,
		To:          res.SessionID,
		Body:        "Continue after downtime",
		FromHarness: "claude",
	}
	if got := w.d.deliverTo(context.Background(), ls, msg); !got.Delivered {
		t.Fatalf("deliverTo follow-up = %+v, want Delivered=true", got)
	}
	n2 := w.waitNotice(t, 2)[1]
	if !strings.Contains(n2.Body, "Resumed cursor task done.") {
		t.Errorf("follow-up notice lacks resumed report:\n%s", n2.Body)
	}
	invocations := readCursorArgInvocations(t, dir)
	if len(invocations) != 2 {
		t.Fatalf("expected 2 cursor-agent invocations, got %d: %v", len(invocations), invocations)
	}
	i := slices.Index(invocations[1], "--resume")
	if i < 0 || i+1 >= len(invocations[1]) || invocations[1][i+1] != "conv-cursor-restart-1" {
		t.Errorf("second args %v do not pass --resume conv-cursor-restart-1", invocations[1])
	}
}
