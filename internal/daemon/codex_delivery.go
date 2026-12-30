package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// Codex reports queued message IDs in the queue and in user message items.
// Check both before recovering a message whose start notice was missed.

// codexRelinkWait is how long a send waits for the next link to the app server.
const codexRelinkWait = 10 * time.Second

// queueAdd puts one message in the thread's queue. When the link ends during
// the send, it tries once more on the next link.
func (a *codexAdapter) queueAdd(ctx context.Context, rpc *codexRPC, thread, msgID, text string) error {
	since := time.Now()
	err := codexQueueAdd(ctx, rpc, thread, msgID, text)
	if !errors.Is(err, errCodexLinkEnded) {
		return err
	}
	next := a.nextClient(ctx, rpc)
	if next == nil {
		return err
	}
	a.d.Logf("codex: the link ended while sending %s; trying once more", msgID)
	// The app server can have the message even though its answer was lost.
	// Read the queue first, as codexDeliveryState does.
	queuedID, err := codexQueuedID(ctx, next, thread, msgID)
	if err != nil || queuedID != "" {
		return err
	}
	if found, err := codexTurnTook(ctx, next, thread, msgID, since); err != nil || found {
		return err
	}
	return codexQueueAdd(ctx, next, thread, msgID, text)
}

// nextClient waits for the link that follows old. Nil when none comes in time.
func (a *codexAdapter) nextClient(ctx context.Context, old *codexRPC) *codexRPC {
	ctx, cancel := context.WithTimeout(ctx, codexRelinkWait)
	defer cancel()
	for ctx.Err() == nil {
		if rpc := a.client(); rpc != nil && rpc != old && !rpc.isDead() {
			return rpc
		}
		sleepCtx(ctx, 50*time.Millisecond)
	}
	return nil
}

// codexQueueAdd puts one message in a thread's queue, with its ID as the
// client ID of the user message item that takes it.
func codexQueueAdd(ctx context.Context, rpc *codexRPC, thread, msgID, text string) error {
	_, err := rpc.call(ctx, "thread/queue/add", map[string]any{
		"threadId":            thread,
		"clientUserMessageId": msgID,
		"input":               []map[string]any{{"type": "text", "text": text, "text_elements": []any{}}},
	})
	return err
}

// expectQueuedNotice makes the adapter record the notice for msgID. Deliver
// calls it before the queue call: Codex starts the turn of an idle thread at
// once, so the notice can be read before the call returns, and a notice for a
// message nobody expects is dropped. The check would then see no turn and send
// the message a second time.
func (a *codexAdapter) expectQueuedNotice(msgID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.queued == nil {
		a.queued = map[string]bool{}
	}
	a.queued[msgID] = false
}

// forgetQueuedNotice undoes expectQueuedNotice for a message that was not queued.
func (a *codexAdapter) forgetQueuedNotice(msgID string) {
	a.mu.Lock()
	delete(a.queued, msgID)
	a.mu.Unlock()
}

// watchQueuedDelivery starts the check of one queued message of a Codex thread.
// label starts its log lines. The check ends when current says the thread is no
// longer the one to deliver to. The caller has called expectQueuedNotice before
// it queued the message.
func (a *codexAdapter) watchQueuedDelivery(label string, target protocol.SessionInfo, m protocol.Message, text string, current func() bool) {
	native, msgID := target.NativeID, m.ID
	// The message was sent before now, and a send that had to wait for a new
	// link takes a while, so turns from a bit earlier count too.
	since := time.Now().Add(-time.Minute)
	resent := false
	a.d.confirmDelivery("codex\x00"+native, deliveryWatch{
		label: label,
		msgID: msgID,
		gone:  func() bool { return !a.isThread(native) || !current() },
		check: func(ctx context.Context) bool {
			a.mu.Lock()
			taken, rpc := a.queued[msgID], a.rpc
			a.mu.Unlock()
			if taken {
				a.d.Logf("%s.delivery_confirmed msg=%s", label, msgID)
				return true
			}
			if rpc == nil {
				return false
			}
			queuedID, status, found, err := codexDeliveryState(ctx, rpc, native, msgID, since)
			if err != nil {
				a.d.Logf("%s.delivery_check_failed msg=%s detail=%q", label, msgID, err.Error())
				return false
			}
			if found {
				a.d.Logf("%s.delivery_confirmed msg=%s", label, msgID)
				return true
			}
			if queuedID != "" {
				if status != "idle" {
					return false
				}
				_, err = rpc.call(ctx, "thread/queue/start", map[string]any{"threadId": native, "queuedSubmissionId": queuedID})
				if err != nil {
					a.d.Logf("%s.delivery_check_failed msg=%s detail=%q", label, msgID, err.Error())
					return false
				}
				a.d.Logf("%s.delivery_confirmed msg=%s", label, msgID)
				return true
			}
			if resent {
				a.d.Logf("%s.delivery_unconfirmed msg=%s reason=missing_after_retry", label, msgID)
				return true
			}
			a.d.Logf("%s.delivery_retry msg=%s", label, msgID)
			resent = true
			if err := a.queueAdd(ctx, rpc, native, msgID, text); err != nil {
				a.d.Logf("%s.delivery_unconfirmed msg=%s reason=retry_failed detail=%q", label, msgID, err.Error())
				return true
			}
			return false
		},
		done: func() {
			a.mu.Lock()
			delete(a.queued, msgID)
			a.mu.Unlock()
		},
	})
}

// Read the queue first: an entry that moves to a turn during these reads is
// then found in either the queue snapshot or the later turns.
func codexDeliveryState(ctx context.Context, rpc *codexRPC, native, msgID string, since time.Time) (queuedID, status string, found bool, err error) {
	if queuedID, err = codexQueuedID(ctx, rpc, native, msgID); err != nil {
		return
	}
	raw, err := rpc.call(ctx, "thread/read", map[string]any{"threadId": native, "includeTurns": false})
	if err != nil {
		return
	}
	var result codexThreadRead
	if err = json.Unmarshal(raw, &result); err != nil {
		return
	}
	status = result.Thread.Status.Type
	if status != "idle" && status != "active" {
		err = fmt.Errorf("thread status is %q", status)
		return
	}
	found, err = codexTurnTook(ctx, rpc, native, msgID, since)
	return
}

// codexQueuedID is the queue entry of a message, or "" when it is not queued.
func codexQueuedID(ctx context.Context, rpc *codexRPC, native, msgID string) (string, error) {
	cursor := ""
	for {
		params := map[string]any{"threadId": native}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := rpc.call(ctx, "thread/queue/list", params)
		if err != nil {
			return "", err
		}
		var page struct {
			Data []struct {
				ID       string `json:"id"`
				ClientID string `json:"clientUserMessageId"`
			} `json:"data"`
			Next string `json:"nextCursor"`
		}
		if err = json.Unmarshal(raw, &page); err != nil {
			return "", err
		}
		for _, q := range page.Data {
			if q.ClientID == msgID {
				if q.ID == "" {
					return "", fmt.Errorf("queued message has no submission ID")
				}
				return q.ID, nil
			}
		}
		if page.Next == "" {
			return "", nil
		}
		if page.Next == cursor {
			return "", fmt.Errorf("repeated queue cursor")
		}
		cursor = page.Next
	}
}

// codexTurnTook says whether a turn took a message sent at since. A queued
// message starts a turn of its own and is its first user message, which the
// summary view holds. The newest turn from before the send is the last one
// looked at: it was the running turn then.
func codexTurnTook(ctx context.Context, rpc *codexRPC, native, msgID string, since time.Time) (found bool, err error) {
	err = codexEachTurn(ctx, rpc, native, codexTurnQuery{view: "summary", sort: "desc", limit: 5}, func(t codexTurn) bool {
		for _, item := range t.Items {
			if item.Type == "userMessage" && item.ClientID == msgID {
				found = true
				return false
			}
		}
		return t.StartedAt == nil || *t.StartedAt >= since.Unix()
	})
	return found, err
}

// noteQueuedTaken records the user message item that carries a queued message's
// ID, so the check of that message sees it. Typed prompts carry a UUID client
// ID (or none) and are not in a.queued, so the check ignores them.
func (a *codexAdapter) noteQueuedTaken(raw json.RawMessage) {
	var p struct {
		Item struct {
			Type     string  `json:"type"`
			ClientID *string `json:"clientId"`
		} `json:"item"`
	}
	if json.Unmarshal(raw, &p) != nil || p.Item.Type != "userMessage" || p.Item.ClientID == nil || *p.Item.ClientID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, watching := a.queued[*p.Item.ClientID]; watching {
		a.queued[*p.Item.ClientID] = true
	}
}

// noteCompaction restores the start context after Codex compacts a peer thread.
func (a *codexAdapter) noteCompaction(method string, raw json.RawMessage) {
	if method != "item/completed" && method != "thread/compacted" {
		return
	}
	var p struct {
		ThreadID string `json:"threadId"`
		Item     struct {
			Type string `json:"type"`
		} `json:"item"`
	}
	if json.Unmarshal(raw, &p) != nil || p.ThreadID == "" || (method == "item/completed" && p.Item.Type != "contextCompaction") || p.ThreadID == a.d.activeCTOCodexThread() {
		return
	}
	a.d.noteCompacted("codex", p.ThreadID, time.Now().Unix(), "codex")
}
