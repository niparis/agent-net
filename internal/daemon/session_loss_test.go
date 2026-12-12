package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A lasting Claude background session that leaves discovery writes one log
// line with what agent-net can still see: the process, its session file, the
// job state and Claude's background service. A second pass writes nothing more,
// and the removal carries a short reason for the session event.
func TestClaudeBackgroundSessionGoneLogsOnce(t *testing.T) {
	dir := t.TempDir()
	sessions := filepath.Join(dir, "sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "jobs", "aodvid1"), 0o700); err != nil {
		t.Fatal(err)
	}
	roster := filepath.Join(dir, "daemon", "roster.json")
	if err := os.MkdirAll(filepath.Dir(roster), 0o700); err != nil {
		t.Fatal(err)
	}
	// The service now runs 2.1.346 while the lost session started on 2.1.345.
	writeLossFile(t, roster, fmt.Sprintf(`{"supervisorPid":%d,"updatedAt":%d,"workers":{"other1":{"sessionId":"other","cliVersion":"2.1.346"}}}`,
		os.Getpid(), time.Now().UnixMilli()))
	// A pid that no process has, so the line reports the process gone.
	const pid = 999999
	const native = "10efb1b1-d0eb-4923-9ace-6b394583a9c6"
	writeLossFile(t, filepath.Join(sessions, fmt.Sprint(pid)+".json"), `{"pid":999999,"sessionId":"`+native+
		`","cwd":"/Users/n/code/aod","status":"idle","kind":"bg","version":"2.1.345","jobId":"aodvid1","updatedAt":1}`)
	writeLossFile(t, filepath.Join(dir, "jobs", "aodvid1", "state.json"), `{"state":"done"}`)

	var removals []protocol.SessionRemove
	logs := &syncBuffer{}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	t.Setenv("AGENT_NET_STATE_DIR", t.TempDir())
	t.Setenv("AGENT_NET_SOCKET", filepath.Join(t.TempDir(), "d.sock"))
	d, err := New(Config{
		StateDir:          t.TempDir(),
		SocketPath:        filepath.Join(t.TempDir(), "d.sock"),
		ClaudeSessionsDir: sessions,
		claudeRosterPath:  roster,
		Logger:            log.New(logs, "", 0),
		TempFolders:       []string{},
		testGatewayCall: func(_ context.Context, typ string, params any) (json.RawMessage, bool, error) {
			switch typ {
			case "session.upsert":
				return json.RawMessage(`{"session_id":"s_54699a7aebb740f2"}`), true, nil
			case "session.remove":
				removals = append(removals, params.(protocol.SessionRemove))
				return nil, true, nil
			}
			return nil, false, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)

	info := protocol.SessionInfo{Harness: "claude", NativeID: native, PID: pid, Cwd: "/Users/n/code/aod",
		Name: "AOD Video", Status: "idle", Mode: protocol.ModeBackground}
	d.SetSessions("claude", []protocol.SessionInfo{info})
	if id := d.SessionID("claude", native); id == "" {
		t.Fatal("the session was not registered")
	}

	d.SetSessions("claude", nil)
	lines := logLinesWith(logs.String(), "claude.session.gone")
	if len(lines) != 1 {
		t.Fatalf("log lines = %d, want 1:\n%s", len(lines), logs.String())
	}
	line := lines[0]
	for _, want := range []string{
		"session=s_54699a7aebb740f2", "native=" + native, "pid=999999", "process=gone", "exit=unknown",
		"file=present", "file_status=idle", "file_kind=bg", "file_version=2.1.345",
		"job=aodvid1", "job_state=done", "service=running", "file_version=2.1.345", "claude=2.1.346", "reason=",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("the loss line has no %q:\n%s", want, line)
		}
	}
	if len(removals) != 1 {
		t.Fatalf("session removals = %d, want 1", len(removals))
	}
	reason := removals[0].Reason
	for _, want := range []string{"process gone", "session file present", "job done", "background service running", "Claude Code 2.1.346"} {
		if !strings.Contains(reason, want) {
			t.Errorf("the removal reason has no %q: %q", want, reason)
		}
	}

	// The session is already out of the registry, so a later pass adds nothing.
	d.SetSessions("claude", nil)
	if got := len(logLinesWith(logs.String(), "claude.session.gone")); got != 1 {
		t.Fatalf("a later pass logged again: %d lines", got)
	}
	if len(removals) != 1 {
		t.Fatalf("a later pass removed the session again: %d removals", len(removals))
	}
}

// A worker or a foreground session that goes away is not a lasting background
// session, so it is not reported as one.
func TestClaudeWorkerGoneIsNotLogged(t *testing.T) {
	logs := &syncBuffer{}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	t.Setenv("AGENT_NET_STATE_DIR", t.TempDir())
	t.Setenv("AGENT_NET_SOCKET", filepath.Join(t.TempDir(), "d.sock"))
	d, err := New(Config{
		StateDir:          t.TempDir(),
		SocketPath:        filepath.Join(t.TempDir(), "d.sock"),
		ClaudeSessionsDir: filepath.Join(t.TempDir(), "sessions"),
		Logger:            log.New(logs, "", 0),
		TempFolders:       []string{},
		testGatewayCall: func(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
			if typ == "session.upsert" {
				return json.RawMessage(`{"session_id":"s_54699a7aebb740f3"}`), true, nil
			}
			return nil, true, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)
	infos := []protocol.SessionInfo{
		{Harness: "claude", NativeID: "worker-1", PID: 999998, Cwd: "/w", Mode: protocol.ModeBackground,
			Worker: &protocol.WorkerInfo{ID: "w_1"}},
		{Harness: "claude", NativeID: "terminal-1", PID: 999997, Cwd: "/w", Mode: protocol.ModeForeground},
		{Harness: "claude", NativeID: "stopped-1", PID: 999996, Cwd: "/w", Mode: protocol.ModeBackground},
	}
	d.SetSessions("claude", infos)
	// The owner or the CTO stopped this one through agent-net: its cause is
	// known, so it is not an unexplained loss.
	d.mu.Lock()
	stopped := d.sessions[key("claude", "stopped-1")]
	d.mu.Unlock()
	if stopped == nil {
		t.Fatal("the owner-stopped session was not registered")
	}
	d.markOwnerStop(stopped, true)
	d.SetSessions("claude", nil)
	if lines := logLinesWith(logs.String(), "claude.session.gone"); len(lines) != 0 {
		t.Fatalf("a worker, foreground or owner-stopped session was reported as a lasting background loss:\n%s", strings.Join(lines, "\n"))
	}
}

// logLinesWith returns the lines of text that contain field.
func logLinesWith(text, field string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, field) {
			out = append(out, line)
		}
	}
	return out
}

func writeLossFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
