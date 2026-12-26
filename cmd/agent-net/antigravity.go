package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/niparis/agent-net/internal/client"
	"github.com/niparis/agent-net/internal/daemon"
	"github.com/niparis/agent-net/internal/protocol"
)

// agyHookTimeout bounds a single hook call so it never stalls agy.
var agyHookTimeout = 5 * time.Second

// logAntigravityHookFailure records hook errors under the state directory so
// failures are visible without writing noise to agy's stdout/stderr. Raw hook
// stdin is never logged.
func logAntigravityHookFailure(event, kind, socket string, hasStartRef bool, err error) {
	dir := daemon.StateDir()
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	f, ferr := os.OpenFile(filepath.Join(dir, "agy-hook.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if ferr != nil {
		return
	}
	defer f.Close()
	errText := ""
	if err != nil {
		errText = err.Error()
	}
	fmt.Fprintf(f, "%s event=%s kind=%s start_ref=%t socket=%q err=%q\n",
		time.Now().UTC().Format(time.RFC3339), event, kind, hasStartRef, socket, errText)
}

// Hook failures are deliberately silent to avoid interrupting agy.
func cmdAntigravityHook(args []string) error {
	runAntigravityHook(args, os.Stdin, os.Stdout, daemon.SocketPath())
	return nil
}

// agentNetMCPServer is how agy names agent-net's MCP server: the plugin name,
// an underscore, then the server name.
const agentNetMCPServer = "agent-net_agent-net"

// antigravityToolApproval answers a PreToolUse hook. Calls to agent-net's own
// MCP server are allowed. Every other call gets "ask", which is agy's normal
// permission prompt, so agy and the owner decide. agy requires a decision on
// every answer: an answer without one is read as deny.
func antigravityToolApproval(in io.Reader) string {
	var p struct {
		ToolCall struct {
			Name string `json:"name"`
			Args struct {
				ServerName string `json:"ServerName"`
			} `json:"args"`
		} `json:"toolCall"`
	}
	b, err := io.ReadAll(io.LimitReader(in, 1<<20))
	if err != nil || json.Unmarshal(b, &p) != nil {
		return `{"decision":"ask"}`
	}
	if p.ToolCall.Name == "call_mcp_tool" && p.ToolCall.Args.ServerName == agentNetMCPServer {
		return `{"decision":"allow"}`
	}
	return `{"decision":"ask"}`
}

func runAntigravityHook(args []string, in io.Reader, out io.Writer, socket string) {
	if len(args) == 2 && args[0] == "antigravity" && args[1] == "PreToolUse" {
		fmt.Fprintln(out, antigravityToolApproval(in))
		return
	}
	event := ""
	if len(args) == 2 && args[0] == "antigravity" {
		event = args[1]
	}
	timeout := agyHookTimeout
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var hasStartRef atomic.Bool
	done := make(chan json.RawMessage, 1)
	go func() {
		result := json.RawMessage(`{}`)
		defer func() { done <- result }()
		if len(args) != 2 || args[0] != "antigravity" {
			return
		}
		switch args[1] {
		case "SessionStart", "PreInvocation", "Stop":
		default:
			return
		}
		b, err := io.ReadAll(io.LimitReader(in, 1<<20))
		if err != nil {
			logAntigravityHookFailure(event, "read_stdin", socket, false, err)
			return
		}
		var p map[string]any
		if err := json.Unmarshal(b, &p); err != nil || p == nil {
			logAntigravityHookFailure(event, "bad_json", socket, false, err)
			return
		}
		p["event"] = args[1]
		// A pane agent-net opened for a start or resume names it here, so the
		// daemon can claim the conversation without searching.
		if ref := os.Getenv(daemon.AgyStartEnv); ref != "" {
			p["startRef"] = ref
			hasStartRef.Store(true)
		} else if ref := os.Getenv(protocol.SessionEnv); ref != "" {
			p["startRef"] = ref
			hasStartRef.Store(true)
		}
		cl, err := client.Dial(socket)
		if err != nil {
			logAntigravityHookFailure(event, "dial", socket, hasStartRef.Load(), err)
			return
		}
		defer cl.Close()
		if _, err = cl.Call(ctx, "hello", map[string]any{"client": "cli", "protocol": protocol.LocalProtocol}); err != nil {
			logAntigravityHookFailure(event, "hello", socket, hasStartRef.Load(), err)
			return
		}
		raw, err := cl.Call(ctx, "agy_hook", p)
		if err != nil {
			logAntigravityHookFailure(event, "agy_hook", socket, hasStartRef.Load(), err)
			return
		}
		if json.Valid(raw) {
			result = raw
		} else {
			logAntigravityHookFailure(event, "bad_reply", socket, hasStartRef.Load(), fmt.Errorf("invalid JSON reply from daemon"))
		}
	}()
	select {
	case b := <-done:
		fmt.Fprintln(out, string(b))
	case <-ctx.Done():
		logAntigravityHookFailure(event, "timeout", socket, hasStartRef.Load(), ctx.Err())
		fmt.Fprintln(out, `{}`)
	}
}
