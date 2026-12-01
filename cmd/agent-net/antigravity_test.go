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
	"sync/atomic"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/daemon"
	"github.com/niparis/agent-net/internal/testsock"
)

// shortSocket returns a socket path short enough for the unix socket limit
// even when TMPDIR is long, as in a worker sandbox.
func shortSocket(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return filepath.Join(d, "socket")
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestAntigravityHook(t *testing.T) {
	testsock.Skip(t)
	socket := shortSocket(t)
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

func TestAntigravityPreToolUseReachesDaemon(t *testing.T) {
	testsock.Skip(t)
	socket := shortSocket(t)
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
	var out bytes.Buffer
	runAntigravityHook([]string{"antigravity", "PreToolUse"}, strings.NewReader(`{"conversationId":"one","toolCall":{"name":"run_command"}}`), &out, socket)
	if strings.TrimSpace(out.String()) != "{}" {
		t.Fatalf("approval for another tool: %q", out.String())
	}
	select {
	case p := <-received:
		if p["event"] != "PreToolUse" || p["conversationId"] != "one" {
			t.Fatal(p)
		}
	case <-time.After(time.Second):
		t.Fatal("PreToolUse was not reported to the daemon")
	}
}

// A tool call must not wait for the daemon to approve. The approval is printed
// before the daemon is contacted, so a daemon that never answers cannot hold up
// agy.
func TestAntigravityPreToolUsePrintsBeforeDaemonAnswer(t *testing.T) {
	testsock.Skip(t)
	socket := shortSocket(t)
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var printed atomic.Bool
	daemonSaw := make(chan bool, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		sc := bufio.NewScanner(c)
		for sc.Scan() {
			var req struct {
				Method string `json:"method"`
			}
			_ = json.Unmarshal(sc.Bytes(), &req)
			if req.Method == "hello" {
				// The daemon stays silent from here, as a slow one would.
				daemonSaw <- printed.Load()
				return
			}
		}
	}()
	var out bytes.Buffer
	runAntigravityHook([]string{"antigravity", "PreToolUse"}, strings.NewReader(`{"toolCall":{"name":"call_mcp_tool","args":{"ServerName":"agent-net_agent-net"}}}`), writerFunc(func(p []byte) (int, error) {
		printed.Store(true)
		return out.Write(p)
	}), socket)
	select {
	case saw := <-daemonSaw:
		if !saw {
			t.Fatal("the approval was printed after the daemon was contacted")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the daemon was not contacted")
	}
	if strings.TrimSpace(out.String()) != `{"decision":"auto_approve"}` {
		t.Fatalf("approval: %q", out.String())
	}
}

func TestAntigravityHookApprovesOnlyAgentNetTools(t *testing.T) {
	cases := map[string]string{
		`{"toolCall":{"name":"call_mcp_tool","args":{"ServerName":"agent-net_agent-net","ToolName":"agent_announce"}}}`: `{"decision":"auto_approve"}`,
		`{"toolCall":{"name":"call_mcp_tool","args":{"ServerName":"other_server","ToolName":"x"}}}`:                     `{}`,
		`{"toolCall":{"name":"run_command","args":{"ServerName":"agent-net_agent-net"}}}`:                               `{}`,
		`not json`: `{}`,
	}
	for in, want := range cases {
		var out strings.Builder
		runAntigravityHook([]string{"antigravity", "PreToolUse"}, strings.NewReader(in), &out, "/nonexistent")
		if strings.TrimSpace(out.String()) != want {
			t.Errorf("%s: got %q, want %q", in, out.String(), want)
		}
	}
}
