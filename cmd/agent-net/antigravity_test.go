package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/daemon"
	"github.com/niparis/agent-net/internal/testsock"
)

func TestAntigravityHook(t *testing.T) {
	testsock.Skip(t)
	t.Setenv("AGENT_NET_STATE_DIR", t.TempDir())
	socket := testsock.Path(t, "socket")
	var out bytes.Buffer
	start := time.Now()
	runAntigravityHook([]string{"antigravity", "Stop"}, strings.NewReader(`{"conversationId":"one"}`), &out, socket)
	if out.String() != "{}\n" || time.Since(start) > time.Second {
		t.Fatalf("no daemon: %q", out.String())
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	received := make(chan map[string]any, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		sc := bufio.NewScanner(c)
		for sc.Scan() {
			var req struct {
				ID     string         `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			_ = json.Unmarshal(sc.Bytes(), &req)
			if req.Method == "agy_hook" {
				received <- req.Params
			}
			fmt.Fprintf(c, `{"id":%q,"result":{}}`+"\n", req.ID)
		}
	}()
	out.Reset()
	t.Setenv(daemon.AgyStartEnv, "start_1")
	runAntigravityHook([]string{"antigravity", "Stop"}, strings.NewReader(`{"conversationId":"one","fullyIdle":true}`), &out, socket)
	if out.String() != "{}\n" {
		t.Fatal(out.String())
	}
	select {
	case p := <-received:
		if p["event"] != "Stop" || p["conversationId"] != "one" || p["fullyIdle"] != true || p["startRef"] != "start_1" {
			t.Fatal(p)
		}
	case <-time.After(time.Second):
		t.Fatal("no event")
	}
}

// agy needs a decision on every PreToolUse answer. An answer without one is
// read as deny, so every case below names one.
func TestAntigravityHookPreToolUseDecisions(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"agent-net server is allowed", `{"toolCall":{"name":"call_mcp_tool","args":{"ServerName":"agent-net_agent-net","ToolName":"agent_announce"}}}`, `{"decision":"allow"}`},
		{"other MCP server goes to agy's prompt", `{"toolCall":{"name":"call_mcp_tool","args":{"ServerName":"tripo","ToolName":"tripo_list_model_assets"}}}`, `{"decision":"ask"}`},
		{"non-MCP tool goes to agy's prompt", `{"toolCall":{"name":"run_command","args":{"CommandLine":"ls"}}}`, `{"decision":"ask"}`},
		{"non-MCP tool named after agent-net server goes to agy's prompt", `{"toolCall":{"name":"run_command","args":{"ServerName":"agent-net_agent-net"}}}`, `{"decision":"ask"}`},
		{"malformed input goes to agy's prompt", `not json`, `{"decision":"ask"}`},
		{"empty input goes to agy's prompt", ``, `{"decision":"ask"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			runAntigravityHook([]string{"antigravity", "PreToolUse"}, strings.NewReader(tc.in), &out, "/nonexistent")
			if out.String() != tc.want+"\n" {
				t.Fatalf("got %q, want %q", out.String(), tc.want+"\n")
			}
		})
	}
}

func TestAntigravityHookLogsFailures(t *testing.T) {
	testsock.Skip(t)
	stateDir := t.TempDir()
	t.Setenv("AGENT_NET_STATE_DIR", stateDir)
	logPath := filepath.Join(stateDir, "agy-hook.log")
	readLog := func() string {
		t.Helper()
		b, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("expected hook failure log at %s: %v", logPath, err)
		}
		return string(b)
	}

	// 1. Bad JSON (must not echo raw input).
	var out bytes.Buffer
	runAntigravityHook([]string{"antigravity", "SessionStart"}, strings.NewReader("not-json-secret-words"), &out, filepath.Join(stateDir, "missing.sock"))
	if out.String() != "{}\n" {
		t.Fatalf("bad json stdout = %q", out.String())
	}
	got := readLog()
	if !strings.Contains(got, "bad_json") {
		t.Fatalf("log missing bad_json: %s", got)
	}
	if strings.Contains(got, "secret-words") {
		t.Fatalf("log leaked raw stdin: %s", got)
	}

	// 2. Dial failure.
	out.Reset()
	runAntigravityHook([]string{"antigravity", "Stop"}, strings.NewReader(`{"conversationId":"c1"}`), &out, filepath.Join(stateDir, "missing.sock"))
	got = readLog()
	if !strings.Contains(got, "dial") {
		t.Fatalf("log missing dial: %s", got)
	}

	// 3. Hello error.
	socket := testsock.Path(t, "hello-err")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		sc := bufio.NewScanner(c)
		if sc.Scan() {
			var req struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(sc.Bytes(), &req)
			fmt.Fprintf(c, `{"id":%q,"error":"hello denied"}`+"\n", req.ID)
		}
	}()
	out.Reset()
	runAntigravityHook([]string{"antigravity", "PreInvocation"}, strings.NewReader(`{"conversationId":"c1"}`), &out, socket)
	got = readLog()
	if !strings.Contains(got, "hello") || !strings.Contains(got, "hello denied") {
		t.Fatalf("log missing hello error: %s", got)
	}

	// 4. Timeout.
	hangSock := testsock.Path(t, "hang")
	hln, err := net.Listen("unix", hangSock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hln.Close() })
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	go func() {
		c, err := hln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		<-release
	}()
	oldTimeout := agyHookTimeout
	agyHookTimeout = 100 * time.Millisecond
	t.Cleanup(func() { agyHookTimeout = oldTimeout })
	out.Reset()
	runAntigravityHook([]string{"antigravity", "Stop"}, strings.NewReader(`{"conversationId":"c1"}`), &out, hangSock)
	got = readLog()
	if !strings.Contains(got, "timeout") {
		t.Fatalf("log missing timeout: %s", got)
	}
}
