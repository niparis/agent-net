package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/niparis/agent-net/internal/protocol"
)

func TestAntigravityMetadata(t *testing.T) {
	var got string
	h := metadataThread("antigravity.google/root_conversation_id")(func(ctx context.Context, _ string, _ mcp.Request) (mcp.Result, error) {
		got, _ = ctx.Value(threadKey{}).(string)
		return nil, nil
	})
	req := &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{}}
	req.Params.SetMeta(map[string]any{"antigravity.google/root_conversation_id": "conversation-1"})
	_, _ = h(context.Background(), "tools/call", req)
	if got != "conversation-1" {
		t.Fatalf("id=%q", got)
	}
}

func TestAntigravityStartRefSentInHello(t *testing.T) {
	dir, err := os.MkdirTemp("", "an-mcp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("unix sockets unavailable: %v", err)
	}
	t.Cleanup(func() { ln.Close() })

	hellos := make(chan map[string]any, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc := bufio.NewScanner(c)
				if !sc.Scan() {
					return
				}
				var req struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
					Params map[string]any  `json:"params"`
				}
				if json.Unmarshal(sc.Bytes(), &req) != nil || req.Method != "hello" {
					return
				}
				hellos <- req.Params
				resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{"version": "dev"}})
				c.Write(append(resp, '\n'))
			}(c)
		}
	}()

	t.Setenv(protocol.StartIDEnv, "start_abc")
	t.Setenv(protocol.SessionEnv, "start_fallback")
	rt := &threadRouter{socket: sock, cwd: dir, version: "dev", harness: "agy", failures: &failureLog{}, perThread: map[string]*Daemon{}}
	rt.root = rt.newDaemon("")
	t.Cleanup(rt.Close)
	if _, err := rt.root.conn(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := <-hellos
	if got["start_ref"] != "start_abc" {
		t.Fatalf("root hello start_ref = %v, want start_abc", got["start_ref"])
	}
	if _, err := rt.daemonFor("conv-1").conn(context.Background()); err != nil {
		t.Fatal(err)
	}
	got = <-hellos
	if got["start_ref"] != "start_abc" || got["native_id"] != "conv-1" {
		t.Fatalf("thread hello = %v, want start_ref=start_abc native_id=conv-1", got)
	}

	// Falls back to AGENT_NET_SESSION when AGENT_NET_START_ID is unset.
	t.Setenv(protocol.StartIDEnv, "")
	rt2 := &threadRouter{socket: sock, cwd: dir, version: "dev", harness: "agy", failures: &failureLog{}, perThread: map[string]*Daemon{}}
	rt2.root = rt2.newDaemon("")
	t.Cleanup(rt2.Close)
	if _, err := rt2.root.conn(context.Background()); err != nil {
		t.Fatal(err)
	}
	got = <-hellos
	if got["start_ref"] != "start_fallback" {
		t.Fatalf("fallback hello start_ref = %v, want start_fallback", got["start_ref"])
	}
}
