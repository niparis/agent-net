package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestCursorWorkerArgs(t *testing.T) {
	wrapped := cursorWorkerArgs([]string{"--model", "fake-model"}, true, "", "do the task")
	wantWrapped := []string{"-p", "--output-format", "stream-json", "--force", "--trust", "--sandbox", "disabled", "--model", "fake-model", "--", "do the task"}
	if !reflect.DeepEqual(wrapped, wantWrapped) {
		t.Errorf("wrapped args = %v, want %v", wrapped, wantWrapped)
	}
	unwrapped := cursorWorkerArgs(nil, false, "conv-123", "-dash prompt")
	wantUnwrapped := []string{"-p", "--output-format", "stream-json", "--force", "--trust", "--sandbox", "enabled", "--resume", "conv-123", "--", "-dash prompt"}
	if !reflect.DeepEqual(unwrapped, wantUnwrapped) {
		t.Errorf("unwrapped args = %v, want %v", unwrapped, wantUnwrapped)
	}
}

func TestParseCursorStreamEvents(t *testing.T) {
	initLine := `{"type":"system","subtype":"init","session_id":"conv-cursor-42"}`
	ev, ok := parseCursorStreamEvent([]byte(initLine))
	if !ok || ev.Type != "system" || ev.Subtype != "init" || ev.SessionID != "conv-cursor-42" {
		t.Fatalf("init event = %+v ok=%v", ev, ok)
	}

	progLine := `{"type":"assistant","session_id":"conv-cursor-42","message":{"content":[{"type":"text","text":"Working..."}]}}`
	ev, ok = parseCursorStreamEvent([]byte(progLine))
	if !ok || ev.Type != "assistant" || ev.SessionID != "conv-cursor-42" {
		t.Fatalf("assistant event = %+v ok=%v", ev, ok)
	}

	resLine := `{"type":"result","subtype":"success","is_error":false,"session_id":"conv-cursor-42","result":"All done.\ncomplete: yes","usage":{"inputTokens":1200,"outputTokens":300,"cacheReadTokens":400,"cacheWriteTokens":50}}`
	ev, ok = parseCursorStreamEvent([]byte(resLine))
	if !ok || ev.Type != "result" || ev.IsError || ev.Result != "All done.\ncomplete: yes" {
		t.Fatalf("result event = %+v ok=%v", ev, ok)
	}
	if ev.Usage.InputTokens != 1200 || ev.Usage.OutputTokens != 300 || ev.Usage.CacheReadTokens != 400 || ev.Usage.CacheWriteTokens != 50 {
		t.Fatalf("usage = %+v", ev.Usage)
	}

	errLine := `{"type":"result","subtype":"error","is_error":true,"session_id":"conv-cursor-42","result":"Authentication required"}`
	ev, ok = parseCursorStreamEvent([]byte(errLine))
	if !ok || !ev.IsError || ev.Subtype != "error" || ev.Result != "Authentication required" {
		t.Fatalf("error event = %+v ok=%v", ev, ok)
	}
}

func TestCursorWorkerOSSandboxPolicy(t *testing.T) {
	ready := func() error { return nil }
	missing := func() error { return os.ErrNotExist }
	if got, err := osSandboxDecide(osSandboxDefault, "cursor", "", ready); err != nil || got != osSandboxName {
		t.Errorf("default cursor = %q, %v; want %q", got, err, osSandboxName)
	}
	if _, err := osSandboxDecide(osSandboxDefault, "cursor", "", missing); err == nil {
		t.Error("default cursor must refuse when OS sandbox tool is missing")
	}
	if got, err := osSandboxDecide(osSandboxExplicit, "cursor", "", ready); err != nil || got != osSandboxName {
		t.Errorf("explicit cursor = %q, %v; want %q", got, err, osSandboxName)
	}
	if !osSandboxHarness("cursor") {
		t.Error("osSandboxHarness(cursor) must be true")
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	xdg := filepath.Join(home, ".config")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	linuxCfg := filepath.Join(xdg, "cursor")
	if err := os.MkdirAll(linuxCfg, 0o700); err != nil {
		t.Fatal(err)
	}
	appSupport := filepath.Join(home, "Library", "Application Support", "cursor")
	if err := os.MkdirAll(appSupport, 0o700); err != nil {
		t.Fatal(err)
	}
	wantDot := resolved(filepath.Join(home, ".cursor"))

	linuxDirs, err := cursorStateDirsFor("linux")
	if err != nil {
		t.Fatalf("cursorStateDirsFor(linux): %v", err)
	}
	if want := []string{wantDot, resolved(linuxCfg)}; !slices.Equal(linuxDirs, want) {
		t.Errorf("cursorStateDirsFor(linux) = %v, want %v", linuxDirs, want)
	}

	darwinDirs, err := cursorStateDirsFor("darwin")
	if err != nil {
		t.Fatalf("cursorStateDirsFor(darwin): %v", err)
	}
	if want := []string{wantDot}; !slices.Equal(darwinDirs, want) {
		t.Errorf("cursorStateDirsFor(darwin) = %v, want %v (must not bind Application Support/cursor)", darwinDirs, want)
	}
}

func cursorInventory(context.Context) []protocol.HarnessInfo {
	return []protocol.HarnessInfo{{Name: "cursor", SignedIn: "yes", Models: []string{"fake-cursor-model"}}}
}

func TestCursorWorkerLaunchStreamHandbackAndResume(t *testing.T) {
	dir := t.TempDir()
	argsLog := filepath.Join(dir, "args.jsonl")
	wrapLog := filepath.Join(dir, "wrap.txt")
	bin := filepath.Join(dir, "cursor-agent")
	script := `#!/bin/sh
args_file=` + shellQuote(argsLog) + `
python3 - "$args_file" "$@" <<'PY'
import json, sys
out = sys.argv[1]
args = sys.argv[2:]
with open(out, "a") as f:
    f.write(json.dumps(args) + "\n")
resumed = "--resume" in args
if resumed:
    sid = args[args.index("--resume") + 1]
    msg = "Resumed task complete.\ncomplete: yes"
else:
    sid = "conv-cursor-99"
    msg = "Initial task complete.\ncomplete: yes"
print(json.dumps({"type": "system", "subtype": "init", "session_id": sid}), flush=True)
print(json.dumps({"type": "assistant", "session_id": sid, "message": {"content": [{"type": "text", "text": "Working"}]}}), flush=True)
print(json.dumps({"type": "result", "subtype": "success", "is_error": False, "session_id": sid, "result": msg, "usage": {"inputTokens": 500, "outputTokens": 120, "cacheReadTokens": 100, "cacheWriteTokens": 20}}), flush=True)
PY
`
	writeExecutable(t, bin, script)

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.OSSandbox = []string{"shop"}
	set.StartTimeout = scaled(20 * time.Second)
	w := startWorkerNodeWithDetect(t, g, set, cursorInventory, func(c *Config) {
		c.HarnessPaths = map[string]string{"cursor": bin}
		c.testOSSandboxReady = func() error { return nil }
		c.testOSSandboxWrap = func(workerID, wrappedBin string, wrappedArgs []string) (string, []string) {
			_ = os.WriteFile(wrapLog, []byte(workerID+" "+wrappedBin), 0o600)
			return wrappedBin, wrappedArgs
		}
	})
	w.register(t, newRepo(t, "shop"))

	res := w.mustStart(t, protocol.WorkerStartRequest{
		Project:   "shop",
		Harness:   "cursor",
		Model:     "fake-cursor-model",
		Task:      "Do cursor work",
		Isolation: protocol.IsolationWorktree,
	})
	if res.OSSandbox != osSandboxName {
		t.Errorf("start os_sandbox = %q, want %q", res.OSSandbox, osSandboxName)
	}
	n := w.waitNotice(t, 1)[0]
	for _, want := range []string{"status: done", "Initial task complete."} {
		if !strings.Contains(n.Body, want) {
			t.Errorf("notice lacks %q:\n%s", want, n.Body)
		}
	}
	if _, err := os.Stat(wrapLog); err != nil {
		t.Errorf("OS sandbox wrapper was not called: %v", err)
	}

	// Verify command line and native conversation ID.
	rawArgs, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 invocation, got %d: %s", len(lines), rawArgs)
	}
	var firstArgs []string
	if err := json.Unmarshal([]byte(lines[0]), &firstArgs); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"-p", "--output-format", "stream-json", "--force", "--trust", "--sandbox", "disabled", "--model", "fake-cursor-model"} {
		if !slices.Contains(firstArgs, want) {
			t.Errorf("first args %v missing %q", firstArgs, want)
		}
	}
	wk := w.d.workerBySession(res.SessionID)
	if wk == nil || wk.nativeID != "conv-cursor-99" {
		t.Fatalf("worker nativeID = %v, want conv-cursor-99", wk)
	}
	owner := wk.owner

	// Wait for the hand-back to finish ending the first worker run.
	eventually(t, "cursor worker ended after handback", func() bool {
		return w.d.workerBySession(res.SessionID) == nil
	})

	// Follow-up message resumes using the conversation id from the stream.
	rres, err := w.d.resumeWorkerSession(context.Background(), res.SessionID, owner, false)
	if err != nil {
		t.Fatalf("resumeWorkerSession: %v", err)
	}
	ls := w.d.sessionByID(res.SessionID)
	if ls == nil {
		t.Fatalf("resumed cursor session not found (want %s, resume=%+v)", res.SessionID, rres)
	}
	msg := protocol.Message{
		From:        owner,
		To:          res.SessionID,
		Body:        "Follow up on cursor work",
		FromHarness: "claude",
	}
	if got := w.d.deliverTo(context.Background(), ls, msg); !got.Delivered {
		t.Fatalf("deliverTo follow-up = %+v, want Delivered=true", got)
	}
	n2 := w.waitNotice(t, 2)[1]
	if !strings.Contains(n2.Body, "Resumed task complete.") {
		t.Errorf("follow-up notice lacks resumed report:\n%s", n2.Body)
	}
	rawArgs, err = os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	lines = strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 invocations, got %d: %s", len(lines), rawArgs)
	}
	var secondArgs []string
	if err := json.Unmarshal([]byte(lines[1]), &secondArgs); err != nil {
		t.Fatal(err)
	}
	i := slices.Index(secondArgs, "--resume")
	if i < 0 || i+1 >= len(secondArgs) || secondArgs[i+1] != "conv-cursor-99" {
		t.Errorf("second args %v do not resume conv-cursor-99", secondArgs)
	}
}
