package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestCodexRetainedSubscriptionDoesNotAnswerApproval(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c, err := websocket.Accept(w, req, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		replies := 0
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var msg struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if json.Unmarshal(data, &msg) != nil {
				return
			}
			if msg.Method == "" {
				replies++
				continue
			}
			if len(msg.ID) == 0 {
				continue
			}
			result := any(map[string]any{})
			if msg.Method == "test/barrier" {
				result = replies
			}
			b, _ := json.Marshal(map[string]any{"id": msg.ID, "result": result})
			if c.Write(ctx, websocket.MessageText, b) != nil {
				return
			}
			if msg.Method == "thread/resume" {
				// The notification is processed after the approval in the same read loop.
				for _, frame := range []string{
					`{"id":"approval-1","method":"item/commandExecution/requestApproval","params":{"threadId":"saved-thread"}}`,
					`{"method":"test/approval-processed"}`,
				} {
					if c.Write(ctx, websocket.MessageText, []byte(frame)) != nil {
						return
					}
				}
			}
		}
	}))
	defer srv.Close()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	processed := make(chan struct{}, 1)
	rpc, err := startCodexRPC(ctx, c, 0, "test", func(method string, _ json.RawMessage) {
		if method == "test/approval-processed" {
			processed <- struct{}{}
		}
	}, leaveCodexRequestUnanswered)
	if err != nil {
		t.Fatal(err)
	}
	d := &Daemon{}
	d.retainOwnerCodex("saved-thread", rpc)
	defer d.closeOwnerCodex()
	if _, err := rpc.call(ctx, "thread/resume", map[string]any{"threadId": "saved-thread"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-processed:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// FIFO delivery makes the barrier observe any approval reply already written.
	raw, err := rpc.call(ctx, "test/barrier", nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "0" {
		t.Fatalf("retained subscription answered approval: %s replies", raw)
	}
}
