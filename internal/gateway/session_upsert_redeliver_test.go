package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/niparis/agent-net/internal/protocol"
)

// linkFrames is a node link whose frames the test reads.
type linkFrames struct {
	ws     *websocket.Conn
	frames chan []byte
}

func dialLinkFrames(t *testing.T, url, token string) *linkFrames {
	t.Helper()
	ws, _, err := websocket.Dial(context.Background(), url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	l := &linkFrames{ws: ws, frames: make(chan []byte, 64)}
	go func() {
		for {
			_, raw, err := ws.Read(context.Background())
			if err != nil {
				return
			}
			l.frames <- raw
		}
	}()
	return l
}

func (l *linkFrames) send(t *testing.T, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.ws.Write(context.Background(), websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
}

// next returns the next frame of this type. A frame of another type is skipped.
func (l *linkFrames) next(t *testing.T, kind string) []byte {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case raw := <-l.frames:
			var h protocol.Header
			if json.Unmarshal(raw, &h) == nil && h.Type == kind {
				return raw
			}
		case <-deadline:
			t.Fatalf("no %s frame on the link", kind)
		}
	}
}

// result returns the data of the answer to request id.
func (l *linkFrames) result(t *testing.T, id string) json.RawMessage {
	t.Helper()
	raw := l.next(t, "result")
	var r struct {
		ID   string          `json:"id"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &r); err != nil || r.ID != id {
		t.Fatalf("answer %s for %q: %v", raw, id, err)
	}
	return r.Data
}

// A daemon that restarts reconnects before its adapter has found every session.
// The session.sync then leaves the session out, and it registers by
// session.upsert a moment later. A message that was dispatched to the old link
// and never reported must go out again then, or it waits for ever: the worker
// task of a worker that the daemon adopts after a restart was lost this way.
func TestDispatchedMessageIsSentAgainWhenItsSessionRegistersAfterTheSync(t *testing.T) {
	g, url, node, token := newQuietLinkGateway(t, time.Millisecond)
	first := dialLinkFrames(t, url, token)
	first.send(t, map[string]any{"type": "hello", "id": "h1", "hostname": "test-host"})
	first.result(t, "h1")
	worker := protocol.SessionInfo{Harness: "fake", NativeID: "worker", Name: "worker"}
	sender := protocol.SessionInfo{Harness: "fake", NativeID: "sender", Name: "sender"}
	first.send(t, map[string]any{"type": "session.sync", "id": "s1", "sessions": []protocol.SessionInfo{worker, sender}})
	var synced struct {
		Sessions []struct {
			NativeID  string `json:"native_id"`
			SessionID string `json:"session_id"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(first.result(t, "s1"), &synced); err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, s := range synced.Sessions {
		ids[s.NativeID] = s.SessionID
	}
	m, _, err := g.store.StoreMessage(protocol.MsgSend{Sender: ids["sender"], Recipient: ids["worker"], Type: protocol.TypeRequest, Body: "the task"})
	if err != nil {
		t.Fatal(err)
	}
	g.dispatch(context.Background(), m)
	first.next(t, "msg.deliver") // the old daemon got it and stopped before it reported
	first.ws.CloseNow()
	waitLink(t, "the node to go offline", func() bool { return !nodeConnected(g, node) })

	second := dialLinkFrames(t, url, token)
	second.send(t, map[string]any{"type": "hello", "id": "h2", "hostname": "test-host"})
	second.result(t, "h2")
	second.send(t, map[string]any{"type": "session.sync", "id": "s2", "sessions": []protocol.SessionInfo{sender}})
	second.result(t, "s2")
	second.send(t, map[string]any{"type": "session.upsert", "id": "u2", "session": worker})
	second.result(t, "u2")

	var got protocol.MsgDeliver
	if err := json.Unmarshal(second.next(t, "msg.deliver"), &got); err != nil {
		t.Fatal(err)
	}
	if got.Message.ID != m.ID {
		t.Fatalf("sent %s again, want %s", got.Message.ID, m.ID)
	}
}
