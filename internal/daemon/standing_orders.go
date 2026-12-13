package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

// Standing orders are the owner's durable instructions to the CTO. The gateway
// keeps them, so they survive CTO restarts and machine changes. The CTO reads
// them with cto_standing_orders; they are not in its start text.

// standingOrdersOp runs one standing order call. source is who saves: the
// owner's own words from the TUI, or the CTO on the owner's instruction.
func (d *Daemon) standingOrdersOp(ctx context.Context, q protocol.StandingOrdersRequest, source string) (protocol.StandingOrdersResult, error) {
	var res protocol.StandingOrdersResult
	var frame string
	switch q.Action {
	case "search", "history", "update":
		frame = "standing." + q.Action
	case protocol.StandingActionSave:
		frame = "standing.save"
		q.Source = source
		q.Restore = nil
	case protocol.StandingActionList, protocol.StandingActionRead:
		frame = "standing.list"
	case protocol.StandingActionRemove:
		frame = "standing.remove"
		if strings.TrimSpace(q.ID) == "" {
			return res, errors.New("remove needs the id of the standing order")
		}
	case "":
		if q.Restore == nil {
			return res, errors.New("standing orders action must be save, read, list or remove")
		}
		// The undo of a removal puts the order back as it was.
		frame = "standing.save"
	default:
		return res, errors.New("standing orders action must be save, read, list or remove")
	}
	raw, err := d.call(ctx, frame, q)
	if err != nil {
		return res, err
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return res, err
	}
	if q.Action == protocol.StandingActionRead {
		if strings.TrimSpace(q.ID) == "" {
			return res, nil
		}
		res.Order = nil
		for i := range res.Orders {
			if res.Orders[i].ID == q.ID {
				res.Order = &res.Orders[i]
			}
		}
		if res.Order == nil {
			return res, errors.New("no standing order " + q.ID)
		}
	}
	return res, nil
}

// ctoStandingOrders is the CTO's cto_standing_orders tool. A save or a remove
// leaves an Inbox notice with an undo, like the CTO's other changes.
func (d *Daemon) ctoStandingOrders(ctx context.Context, raw json.RawMessage) (any, error) {
	var q protocol.StandingOrdersRequest
	if json.Unmarshal(raw, &q) != nil {
		return nil, errors.New("bad standing orders arguments")
	}
	res, err := d.standingOrdersOp(ctx, q, protocol.StandingSourceCTO)
	if err != nil {
		return nil, err
	}
	var text, diff string
	var undo protocol.StandingOrdersRequest
	switch q.Action {
	case protocol.StandingActionSave:
		if res.Order == nil {
			return res, nil
		}
		text, diff = "CTO saved a standing order: "+cleanLine(res.Order.Text), "added: "+res.Order.Text
		undo = protocol.StandingOrdersRequest{Action: protocol.StandingActionRemove, ID: res.Order.ID}
	case protocol.StandingActionRemove:
		if res.Order == nil {
			return res, nil
		}
		text, diff = "CTO removed a standing order: "+cleanLine(res.Order.Text), "removed: "+res.Order.Text
		undo = protocol.StandingOrdersRequest{Restore: res.Order}
	default:
		return res, nil
	}
	d.Logf("cto.action %s (%s)", text, diff)
	_ = undo
	return res, nil
}

// ctoStartBlock is what a new CTO conversation reads besides its brief: its
// charter, read through context.get as every other session reads it, and the
// titles of its gateway notes (decision 0158). The CTO has no policy-hook turn,
// which is how a coding Claude session gets the notes index, so its start text
// is the one place it can arrive. Before the CTO's network session exists there
// is no charter or notes to show.
func (d *Daemon) ctoStartBlock(ctx context.Context) string {
	sid := d.ctoSessionID()
	if sid == "" {
		return ""
	}
	charter, notes := d.sessionContext(ctx, sid, "")
	return joinCharter(charter, notes)
}

// ctoSystemPrompt is the CTO brief plus its start block, for a harness that
// starts a conversation with a system prompt.
func (d *Daemon) ctoSystemPrompt(ctx context.Context) string {
	if block := d.ctoStartBlock(ctx); block != "" {
		return ctoBrief + "\n\n" + block
	}
	return ctoBrief
}

// ctoFirstTurn puts the start block in front of the first message of a
// conversation, for a harness whose system prompt is fixed at process start.
func (d *Daemon) ctoFirstTurn(ctx context.Context, text string) string {
	if block := d.ctoStartBlock(ctx); block != "" {
		return block + "\n\n" + text
	}
	return text
}
