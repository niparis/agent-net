package daemon

import (
	"context"
	"encoding/json"

	"github.com/niparis/agent-net/internal/protocol"
)

// The start block is the charter and the note titles of a
// session. Each harness gets it at start (ctoFirstTurn and the system prompt for
// the CTO, the thread instructions for Codex). Claude gets it again after a
// compaction from its PostCompact hook, which is the charter's per-turn path
// (policy.go). The other harnesses do not have that hook, so after their
// compaction event the next turn carries the block again (decision 0171, part b).

// markStartContextDue records that a session compacted, so its next turn carries
// the start block again. An empty session ID changes nothing.
func (d *Daemon) markStartContextDue(sid string) {
	if sid == "" {
		return
	}
	d.startDueMu.Lock()
	defer d.startDueMu.Unlock()
	if d.startDue == nil {
		d.startDue = map[string]bool{}
	}
	d.startDue[sid] = true
}

// takeStartContextDue reports whether the session's next turn must carry the
// start block, and clears the mark: one compaction sends the block once.
func (d *Daemon) takeStartContextDue(sid string) bool {
	d.startDueMu.Lock()
	defer d.startDueMu.Unlock()
	due := d.startDue[sid]
	delete(d.startDue, sid)
	return due
}

// prependStartBlock puts a start block in front of a turn's text.
func prependStartBlock(block, text string) string {
	if block == "" {
		return text
	}
	return block + "\n\n" + text
}

// hideStartBlocks removes the start block from the owner's messages in a
// timeline read. Every other message passes through as it is.
func hideStartBlocks(messages []json.RawMessage) []json.RawMessage {
	for i, raw := range messages {
		var m struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(raw, &m) != nil || m.Type != protocol.RoleUser {
			continue
		}
		text := protocol.StripStartBlock(m.Text)
		if text == m.Text {
			continue
		}
		if b, ok := messageWithText(raw, text); ok {
			messages[i] = b
		}
	}
	return messages
}

// messageWithText keeps every field of a message and replaces its text.
func messageWithText(raw json.RawMessage, text string) (json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil, false
	}
	quoted, err := json.Marshal(text)
	if err != nil {
		return nil, false
	}
	fields["text"] = quoted
	out, err := json.Marshal(fields)
	if err != nil {
		return nil, false
	}
	return out, true
}

// codexStartBlock is what a Codex thread gets as developer instructions when it
// starts or is resumed, and what it gets again after a compaction. A session
// (sid) reads the charter its turns read, and the titles of its notes. A new
// thread has no session yet, so its charter is resolved for the Agent chosen
// at the start. Either way the Agent level counts, not the repo's alone.
func (d *Daemon) codexStartBlock(ctx context.Context, sid, project, agent string) string {
	if sid == "" {
		return d.orGlobalCharter(ctx, d.newSessionCharter(ctx, project, agent))
	}
	charter, notes, _ := d.sessionContext(ctx, sid, project)
	return joinCharter(d.orGlobalCharter(ctx, charter), notes)
}
