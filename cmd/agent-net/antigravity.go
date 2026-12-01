package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/niparis/agent-net/internal/client"
	"github.com/niparis/agent-net/internal/daemon"
	"github.com/niparis/agent-net/internal/protocol"
)

// Hook failures are deliberately silent to avoid interrupting agy.
func cmdAntigravityHook(args []string) error {
	runAntigravityHook(args, os.Stdin, os.Stdout, daemon.SocketPath())
	return nil
}

// agentNetMCPServer is how agy names agent-net's MCP server: the plugin name,
// an underscore, then the server name.
const agentNetMCPServer = "agent-net_agent-net"

// antigravityToolApproval answers a PreToolUse hook: auto_approve for calls to
// agent-net's own MCP server, nothing for any other tool.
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
		return `{}`
	}
	if p.ToolCall.Name == "call_mcp_tool" && p.ToolCall.Args.ServerName == agentNetMCPServer {
		return `{"decision":"auto_approve"}`
	}
	return `{}`
}

func runAntigravityHook(args []string, in io.Reader, out io.Writer, socket string) {
	event := ""
	if len(args) == 2 && args[0] == "antigravity" {
		event = args[1]
	}
	switch event {
	case "SessionStart", "PreInvocation", "Stop":
	case "PreToolUse":
		// agy runs this on tool calls, so the answer must not wait on the
		// daemon. Answer first, then report the event; a turn that began
		// without PreInvocation still shows busy in the daemon.
		b, _ := io.ReadAll(io.LimitReader(in, 1<<20))
		fmt.Fprintln(out, antigravityToolApproval(bytes.NewReader(b)))
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, _ = sendAntigravityHook(ctx, socket, event, b)
		return
	default:
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan json.RawMessage, 1)
	go func() {
		b, err := io.ReadAll(io.LimitReader(in, 1<<20))
		if err != nil {
			done <- nil
			return
		}
		raw, err := sendAntigravityHook(ctx, socket, event, b)
		if err != nil {
			raw = nil
		}
		done <- raw
	}()
	select {
	case raw := <-done:
		if json.Valid(raw) {
			fmt.Fprintln(out, string(raw))
			return
		}
		fmt.Fprintln(out, `{}`)
	case <-ctx.Done():
		fmt.Fprintln(out, `{}`)
	}
}

// sendAntigravityHook reports one hook to the local daemon and returns its
// answer. It is the only path a hook takes to the daemon.
func sendAntigravityHook(ctx context.Context, socket, event string, b []byte) (json.RawMessage, error) {
	var p map[string]any
	if json.Unmarshal(b, &p) != nil || p == nil {
		return nil, errors.New("invalid hook JSON")
	}
	p["event"] = event
	// A pane agent-net opened for a start names it here, so the daemon can
	// claim the conversation agy created for that start.
	if ref := os.Getenv(daemon.AgyStartEnv); ref != "" {
		p["startRef"] = ref
	}
	cl, err := client.Dial(socket)
	if err != nil {
		return nil, err
	}
	defer cl.Close()
	if _, err = cl.Call(ctx, "hello", map[string]any{"client": "cli", "protocol": protocol.LocalProtocol}); err != nil {
		return nil, err
	}
	raw, err := cl.Call(ctx, "agy_hook", p)
	if err != nil || !json.Valid(raw) {
		return nil, err
	}
	return raw, nil
}
