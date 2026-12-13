package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/niparis/agent-net/internal/client"
	"github.com/niparis/agent-net/internal/testsock"
)

func TestReconnectStopsPermanentRefusal(t *testing.T) {
	socket := testsock.Path(t, "refused.sock")
	refuseHellos(t, socket, "peer check failed: test refusal")
	d := NewDaemon(socket, map[string]any{"client": "mcp"})
	defer d.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	d.Reconnect(ctx, 15*time.Millisecond)
	if ctx.Err() != nil {
		t.Fatal("reconnect kept retrying a permanent refusal")
	}
	// An explicit call must still reach the daemon after background retries stop.
	if _, err := d.Call(ctx, "mcp_tools", nil); err == nil {
		t.Fatal("expected refusal on demand")
	}
}

func TestWatchStopsPermanentRefusal(t *testing.T) {
	calls := 0
	d := NewDynamic(mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil), func(context.Context, string, any) (json.RawMessage, error) {
		calls++
		return nil, client.RemoteError("peer check failed: test refusal")
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	d.Watch(ctx, nil, 15*time.Millisecond)
	if calls != 5 || ctx.Err() != nil {
		t.Fatalf("calls=%d, context=%v", calls, ctx.Err())
	}
}

func TestHelloRetryTransientRecovery(t *testing.T) {
	var r helloRetry
	every := 15 * time.Millisecond
	first, _ := r.next(client.RemoteError("session not discovered"), every, time.Minute)
	second, _ := r.next(client.RemoteError("session not discovered"), every, time.Minute)
	if first != 2*every || second != 4*every {
		t.Fatalf("refusals did not back off: %v, %v", first, second)
	}
	wait, stop := r.next(nil, every, time.Minute)
	if wait != every || stop || r.delay != 0 {
		t.Fatalf("success did not reset retry: %+v", r)
	}
}

func TestHelloRetryConnectionErrorStaysFast(t *testing.T) {
	var r helloRetry
	every := 15 * time.Millisecond
	r.next(client.RemoteError("session not discovered"), every, time.Minute)
	wait, stop := r.next(context.DeadlineExceeded, every, time.Minute)
	if wait != every || stop {
		t.Fatalf("connection failure backed off: %v %v", wait, stop)
	}
}

func TestReconnectHelloTimeoutCoversDiscovery(t *testing.T) {
	if got := helloTimeout(2 * time.Second); got < 5*time.Second {
		t.Fatalf("hello timeout %v is too short", got)
	}
}

func TestReconnectTransientRefusalConnects(t *testing.T) {
	testsock.Skip(t)
	socket := testsock.Path(t, "recover.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var attempts atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					var req struct {
						ID json.RawMessage `json:"id"`
					}
					if json.Unmarshal(sc.Bytes(), &req) != nil {
						return
					}
					out := map[string]any{"id": req.ID, "result": map[string]any{}}
					if attempts.Add(1) <= 2 {
						out["error"] = "session not discovered"
					}
					if json.NewEncoder(c).Encode(out) != nil {
						return
					}
				}
			}()
		}
	}()
	d := NewDaemon(socket, map[string]any{"client": "mcp"})
	defer d.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	connected := false
	d.OnHello = func(string) { connected = true; cancel() }
	d.Reconnect(ctx, 15*time.Millisecond)
	if !connected || attempts.Load() != 3 {
		t.Fatalf("connected=%v attempts=%d", connected, attempts.Load())
	}
}
