package daemon

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A send that fails on a live link is queued. The link's outbox loop must
// send it on that same link, without waiting for a reconnect.
func TestQueuedSendGoesOutOnLiveLink(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	fa := &fakeAdapter{harness: "fake"}
	var mu sync.Mutex
	// The direct send and the first flush fail. The third attempt reaches the gateway.
	failures := 2
	a := startNode(t, g, nodeOpts{adapter: fa, cfg: func(cfg *Config) {
		cfg.testGatewayCall = func(_ context.Context, typ string, params any) (json.RawMessage, bool, error) {
			p, ok := params.(protocol.MsgSend)
			if typ != "msg.send" || !ok || p.IdempotencyKey != "k_first" {
				return nil, false, nil
			}
			mu.Lock()
			defer mu.Unlock()
			if failures > 0 {
				failures--
				return nil, true, errGatewayTimeout
			}
			return nil, false, nil
		}
	}})
	b := startNode(t, g, nodeOpts{cmdline: "pi"})
	fa.setSessions(fakeSession("na", "alice"))
	eventually(t, "alice id", func() bool { return fa.host.SessionID("fake", "na") != "" })
	aliceID := fa.host.SessionID("fake", "na")
	pi, bobID := helloPi(t, b, "nb", "/work/bob", true)

	d := a.d
	d.mu.Lock()
	before := d.lk
	d.mu.Unlock()
	if err := d.Send(context.Background(), protocol.MsgSend{Sender: aliceID, Recipient: bobID, Body: "first", IdempotencyKey: "k_first"}); err != nil {
		t.Fatal(err)
	}
	if err := d.Send(context.Background(), protocol.MsgSend{Sender: aliceID, Recipient: bobID, Body: "second", IdempotencyKey: "k_second"}); err != nil {
		t.Fatal(err)
	}
	// nextPush waits up to 5 s, so a message stuck in the outbox fails here.
	if got := pi.nextPush(); got.Body != "first" {
		t.Fatalf("first push is %q, want %q", got.Body, "first")
	}
	if got := pi.nextPush(); got.Body != "second" {
		t.Fatalf("second push is %q, want %q", got.Body, "second")
	}
	d.mu.Lock()
	after := d.lk
	d.mu.Unlock()
	if after != before {
		t.Fatal("the daemon reconnected: the queued send did not go out on the live link")
	}
}

func TestOutboxOwnerWordsRefillFailureKeepsMessage(t *testing.T) {
	d, err := New(Config{StateDir: t.TempDir(), HomeDir: t.TempDir(), testGatewayCall: func(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
		if typ == protocol.FrameOwnerWordsKeep {
			return nil, true, errGatewayTimeout
		}
		return nil, false, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)
	d.ownerPrompts.by = map[string][]ownerPrompt{"s_a": {{at: time.Now(), text: "please clean these clips"}}}
	raw, err := json.Marshal(protocol.MsgSend{Sender: "s_a", Recipient: "s_b", Body: "act", OwnerWords: "please clean these clips"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.st.enqueue(raw); err != nil {
		t.Fatal(err)
	}
	if _, err := d.refillOutboxOwnerWords(context.Background()); err == nil || d.st.outboxLen() != 1 {
		t.Fatalf("refill error=%v, queued=%d", err, d.st.outboxLen())
	}
}

func TestOutboxNewMessageWaitsForNextPreparedBatch(t *testing.T) {
	var d *Daemon
	var sent []string
	added := false
	var err error
	d, err = New(Config{StateDir: t.TempDir(), HomeDir: t.TempDir(), testGatewayCall: func(_ context.Context, typ string, params any) (json.RawMessage, bool, error) {
		if typ == protocol.FrameOwnerWordsKeep && !added {
			added = true
			raw, _ := json.Marshal(protocol.MsgSend{Sender: "s_a", Recipient: "s_b", Body: "second", IdempotencyKey: "k2"})
			if err := d.st.enqueue(raw); err != nil {
				t.Fatal(err)
			}
			return json.RawMessage(`{}`), true, nil
		}
		if p, ok := params.(protocol.MsgSend); ok {
			sent = append(sent, p.IdempotencyKey)
			return json.RawMessage(`{}`), true, nil
		}
		return nil, false, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)
	d.ownerPrompts.by = map[string][]ownerPrompt{"s_a": {{at: time.Now(), text: "please clean these clips"}}}
	raw, err := json.Marshal(protocol.MsgSend{Sender: "s_a", Recipient: "s_b", Body: "first", OwnerWords: "please clean these clips", IdempotencyKey: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.st.enqueue(raw); err != nil {
		t.Fatal(err)
	}
	if d.flushOutbox(context.Background()) || len(sent) != 1 || sent[0] != "k1" || d.st.outboxLen() != 1 {
		t.Fatalf("first flush: sent=%v queued=%d", sent, d.st.outboxLen())
	}
	if d.flushOutbox(context.Background()) || len(sent) != 2 || sent[1] != "k2" || d.st.outboxLen() != 0 {
		t.Fatalf("second flush: sent=%v queued=%d", sent, d.st.outboxLen())
	}
}

// A gateway fault that the gateway marks as retryable must not drop a queued
// send. The message stays in the outbox, behind nothing and ahead of nothing:
// the next flush sends it first, then the messages after it.
func TestOutboxKeepsSendOnRetryableGatewayFault(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	fault := true
	var attempts []string
	d, err := New(Config{StateDir: t.TempDir(), HomeDir: t.TempDir(), testGatewayCall: func(_ context.Context, typ string, params any) (json.RawMessage, bool, error) {
		p, ok := params.(protocol.MsgSend)
		if typ != "msg.send" || !ok {
			return nil, false, nil
		}
		mu.Lock()
		defer mu.Unlock()
		attempts = append(attempts, p.IdempotencyKey)
		if fault && p.IdempotencyKey == "k1" {
			return nil, true, retryableRemote{RemoteError("gateway storage fault")}
		}
		return json.RawMessage(`{}`), true, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)
	for _, k := range []string{"k1", "k2"} {
		raw, err := json.Marshal(protocol.MsgSend{Sender: "s_a", Recipient: "s_b", Body: k, IdempotencyKey: k})
		if err != nil {
			t.Fatal(err)
		}
		if err := d.st.enqueue(raw); err != nil {
			t.Fatal(err)
		}
	}

	d.flushOutbox(context.Background())
	if n := d.st.outboxLen(); n != 2 {
		t.Fatalf("after a retryable gateway fault the outbox holds %d messages, want 2", n)
	}
	mu.Lock()
	fault = false
	mu.Unlock()
	d.flushOutbox(context.Background())
	if n := d.st.outboxLen(); n != 0 {
		t.Fatalf("outbox holds %d messages after the retry, want 0", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"k1", "k1", "k2"}; len(attempts) != len(want) || attempts[0] != want[0] || attempts[1] != want[1] || attempts[2] != want[2] {
		t.Fatalf("send attempts %v, want %v: k2 must wait behind k1", attempts, want)
	}
}

func TestOutboxOwnerWordsUsesSupportedSendFrame(t *testing.T) {
	var frame string
	d, err := New(Config{StateDir: t.TempDir(), HomeDir: t.TempDir(), testGatewayCall: func(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
		frame = typ
		return nil, true, RemoteError("unknown frame")
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)
	raw, err := json.Marshal(protocol.MsgSend{Sender: "s_a", Recipient: "s_b", Body: "hello", OwnerWords: "please do this", IdempotencyKey: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.st.enqueue(raw); err != nil {
		t.Fatal(err)
	}
	d.flushOutbox(context.Background())
	if frame != protocol.FrameMessageSendOwnerWords {
		t.Fatalf("queued owner words used %q", frame)
	}
}
