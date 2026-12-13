package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// standingOrdersOp runs one call of the TUI's notes section: list the notes,
// remove one, or put a removed one back. The owner's standing orders are gone;
// the table kept its name.
func (d *Daemon) standingOrdersOp(ctx context.Context, q protocol.StandingOrdersRequest) (protocol.StandingOrdersResult, error) {
	var res protocol.StandingOrdersResult
	var frame string
	switch q.Action {
	case protocol.StandingActionList:
		frame = "standing.list"
	case protocol.StandingActionRemove:
		frame = "standing.remove"
		if strings.TrimSpace(q.ID) == "" {
			return res, errors.New("remove needs the id of the note")
		}
	case "":
		if q.Restore == nil {
			return res, errors.New("action must be list or remove")
		}
		// The undo of a removal puts the note back as it was.
		frame = "standing.save"
	default:
		return res, errors.New("action must be list or remove")
	}
	raw, err := d.call(ctx, frame, q)
	if err != nil {
		return res, err
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return res, err
	}
	return res, nil
}

// ctoHandoverPointer points a new conversation at the handover note a switch
// of harness left (decision 0171), or is "" when there is none.
func (d *Daemon) ctoHandoverPointer() string {
	if name := d.latestHandoverNote(); name != "" {
		return protocol.HandoverPointer(name)
	}
	return ""
}

// ctoStartBlock is what a new CTO conversation reads besides its brief: its
// charter, read through context.get as every other session reads it, then the
// titles of its gateway notes (decision 0158) and the pointer to the latest
// handover note. The CTO has no policy-hook turn, which is how a coding
// Claude session gets the notes index, so its start text is the one place it
// can arrive. Before the CTO's network session exists there is no charter or
// notes to show.
func (d *Daemon) ctoStartBlock(ctx context.Context) string {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var charter, notes string
	if sid := d.ctoSessionID(); sid != "" {
		charter, notes = d.sessionContext(cctx, sid, "")
	}
	return joinCharter(charter, joinCharter(notes, d.ctoHandoverPointer()))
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
