package daemon

import (
	"context"
	"encoding/json"
	"strings"
)

// A long thread's history is larger than one reply may be (the read limit of
// startCodexRPC), and such a reply ends the whole connection. So no request
// asks for a history at once: a resume leaves the turns out, and a reader of
// turns takes them in pages.

// codexResumeParams are the fields of every thread/resume.
func codexResumeParams(thread string) map[string]any {
	return map[string]any{"threadId": thread, "excludeTurns": true}
}

type codexCaller interface {
	call(context.Context, string, any) (json.RawMessage, error)
}

// codexTurn is the part of a turn that agent-net reads.
type codexTurn struct {
	Status    string `json:"status"`
	StartedAt *int64 `json:"startedAt"`
	Error     *struct {
		Message string `json:"message"`
	} `json:"error"`
	Items []struct {
		Type     string `json:"type"`
		ClientID string `json:"clientId"`
		Text     string `json:"text"`
		Content  []struct {
			Text string `json:"text"`
		} `json:"content"`
	} `json:"items"`
}

// codexTurnQuery is how to page a thread's turns. The summary view holds only
// the first user message and the last answer of each turn; the full view holds
// every item, so its pages must be short.
type codexTurnQuery struct {
	view, sort string
	limit      int
}

// codexEachTurn calls visit for the turns of a thread until it returns false or
// none is left.
func codexEachTurn(ctx context.Context, rpc codexCaller, thread string, q codexTurnQuery, visit func(codexTurn) bool) error {
	params := map[string]any{"threadId": thread, "itemsView": q.view, "sortDirection": q.sort, "limit": q.limit, "deferImages": true}
	for {
		raw, err := rpc.call(ctx, "thread/turns/list", params)
		if err != nil {
			// Codex has no history to list before the first user message.
			if strings.Contains(err.Error(), "is not materialized yet") {
				return nil
			}
			return err
		}
		var page struct {
			Data []codexTurn `json:"data"`
			Next string      `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return err
		}
		for _, turn := range page.Data {
			if !visit(turn) {
				return nil
			}
		}
		if page.Next == "" || page.Next == params["cursor"] {
			return nil
		}
		params["cursor"] = page.Next
	}
}
