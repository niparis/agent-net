package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/niparis/agent-net/internal/client"
	"github.com/niparis/agent-net/internal/testsock"
)

func TestHelloRetryPermanentRefusalKeepsTrying(t *testing.T) {
	var r helloRetry
	every := 2 * time.Second
	for i := 1; i <= 8; i++ {
		wait := r.next(client.RemoteError("peer check failed: test refusal"), every, time.Minute)
		want := min(every*time.Duration(1<<i), time.Minute)
		if i >= 5 {
			want = time.Minute
		}
		if wait != want {
			t.Fatalf("attempt %d: wait=%v, want %v", i, wait, want)
		}
	}
	wait := r.next(nil, every, time.Minute)
	if wait != every || r.delay != 0 || r.permanent != 0 {
		t.Fatalf("success did not reset retry: %+v", r)
	}
}

func TestWatchPermanentRefusalRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		calls := 0
		var last time.Time
		d := NewDynamic(mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil), func(context.Context, string, any) (json.RawMessage, error) {
			calls++
			if (calls == 6 || calls == 7) && time.Since(last) != 5*time.Minute {
				t.Errorf("attempt %d interval %v, want 5m", calls, time.Since(last))
			}
			last = time.Now()
			if calls <= 6 {
				return nil, client.RemoteError("peer check failed: session not discovered")
			}
			return json.RawMessage(`{"servers":[{"name":"sample","tools":[{"name":"ready","input_schema":{"type":"object"}}]}]}`), nil
		})
		trigger := make(chan struct{}, 1)
		done := make(chan struct{})
		go func() { d.Watch(ctx, trigger, 2*time.Second); close(done) }()
		<-time.NewTimer(60*time.Second + 2*5*time.Minute).C
		synctest.Wait()
		if calls != 7 || len(d.have) != 1 {
			t.Fatalf("calls=%d tools=%v", calls, d.have)
		}
		<-time.NewTimer(2 * time.Second).C
		synctest.Wait()
		if calls != 8 {
			t.Fatalf("success did not reset interval: calls=%d", calls)
		}
		trigger <- struct{}{}
		synctest.Wait()
		if calls != 9 {
			t.Fatalf("trigger did not refresh: calls=%d", calls)
		}
		cancel()
		<-done
	})
}

func TestHelloRetryTransientRecovery(t *testing.T) {
	var r helloRetry
	every := 15 * time.Millisecond
	first := r.next(client.RemoteError("session not discovered"), every, time.Minute)
	second := r.next(client.RemoteError("session not discovered"), every, time.Minute)
	if first != 2*every || second != 4*every {
		t.Fatalf("refusals did not back off: %v, %v", first, second)
	}
	wait := r.next(nil, every, time.Minute)
	if wait != every || r.delay != 0 {
		t.Fatalf("success did not reset retry: %+v", r)
	}
}

func TestHelloRetryConnectionErrorStaysFast(t *testing.T) {
	var r helloRetry
	every := 15 * time.Millisecond
	r.next(client.RemoteError("session not discovered"), every, time.Minute)
	wait := r.next(context.DeadlineExceeded, every, time.Minute)
	if wait != every {
		t.Fatalf("connection failure backed off: %v", wait)
	}
}

func TestReconnectHelloTimeoutCoversDiscovery(t *testing.T) {
	if got := helloTimeout(2 * time.Second); got < 5*time.Second {
		t.Fatalf("hello timeout %v is too short", got)
	}
}

func TestReconnectPermanentRefusalConnects(t *testing.T) {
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
					if attempts.Add(1) <= 6 {
						out["error"] = "peer check failed: session not discovered"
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
	d.reconnect(ctx, 15*time.Millisecond, 40*time.Millisecond)
	if !connected || attempts.Load() != 7 {
		t.Fatalf("connected=%v attempts=%d", connected, attempts.Load())
	}
}
