package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/daemon"
	"github.com/niparis/agent-net/internal/testsock"
)

func TestAntigravityHook(t *testing.T) {
	testsock.Skip(t)
	socket := filepath.Join(t.TempDir(), "socket")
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
