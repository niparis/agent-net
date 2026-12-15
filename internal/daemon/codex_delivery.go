package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// Codex reports queued message IDs in the queue and in user message items.
// Check both before recovering a message whose start notice was missed.

// queueAdd puts one message in the thread's queue.
func (a *codexAdapter) queueAdd(ctx context.Context, rpc *codexRPC, thread, msgID, text string) error {
	return codexQueueAdd(ctx, rpc, thread, msgID, text)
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
			queuedID, status, found, err := codexDeliveryState(ctx, rpc, native, msgID)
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
// then found in either the queue snapshot or the later thread snapshot.
func codexDeliveryState(ctx context.Context, rpc *codexRPC, native, msgID string) (queuedID, status string, found bool, err error) {
	cursor := ""
	for {
		params := map[string]any{"threadId": native}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var raw json.RawMessage
		raw, err = rpc.call(ctx, "thread/queue/list", params)
		if err != nil {
			return
		}
		var page struct {
			Data []struct {
				ID       string `json:"id"`
				ClientID string `json:"clientUserMessageId"`
			} `json:"data"`
			Next string `json:"nextCursor"`
		}
		if err = json.Unmarshal(raw, &page); err != nil {
			return
		}
		for _, q := range page.Data {
			if q.ClientID == msgID {
				if q.ID == "" {
					err = fmt.Errorf("queued message has no submission ID")
					return
				}
				queuedID = q.ID
				break
			}
		}
		if queuedID != "" || page.Next == "" {
			break
		}
		if page.Next == cursor {
			err = fmt.Errorf("repeated queue cursor")
			return
		}
		cursor = page.Next
	}
	var raw json.RawMessage
	raw, err = rpc.call(ctx, "thread/read", map[string]any{"threadId": native, "includeTurns": true})
	if err != nil {
		return
	}
	var result struct {
		Thread struct {
			Status struct {
				Type string `json:"type"`
			} `json:"status"`
			Turns []struct {
				Items []struct {
					Type     string `json:"type"`
					ClientID string `json:"clientId"`
				} `json:"items"`
			} `json:"turns"`
		} `json:"thread"`
	}
	if err = json.Unmarshal(raw, &result); err != nil {
		return
	}
	status = result.Thread.Status.Type
	if status != "idle" && status != "active" {
		err = fmt.Errorf("thread status is %q", status)
		return
	}
	for _, turn := range result.Thread.Turns {
		for _, item := range turn.Items {
			if item.Type == "userMessage" && item.ClientID == msgID {
				found = true
				return
			}
		}
	}
	return
}

// noteQueuedTaken records the user message item that carries a queued message's
// ID, so the check of that message sees it. Typed prompts carry no ID and are
// not for the check.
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
