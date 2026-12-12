package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// The owner's words are his approval (decisions 0165 and 0213), in whichever
// session he typed them. A quote that is there is verified: the change runs at
// once. A quote that is not there is refused. A call with no words goes the old
// way.

type verifiedWordsKey struct{}

// verifiedWords returns the owner's words the daemon verified for this call,
// or "" when the call carries none.
func verifiedWords(ctx context.Context) string {
	s, _ := ctx.Value(verifiedWordsKey{}).(string)
	return s
}

// rememberCTOOwnerPrompt keeps what the owner typed to the CTO. The key is the
// CTO's network session, the same one the CTO's tools run as.
func (d *Daemon) rememberCTOOwnerPrompt(text string) {
	if sid := d.ctoSessionID(); sid != "" {
		d.rememberOwnerPrompt(sid, text)
	}
}

// recordCTOOwnerPrompt keeps a prompt the owner typed in the Claude CTO's
// pane for the next handover note. text is already cut to what he typed. A
// message sent from the TUI is recorded where it is sent, and reaches this
// pane framed as a delivered message, so it is never recorded twice.
func (d *Daemon) recordCTOOwnerPrompt(text string, at time.Time) {
	if err := d.recordCTOOwnerMessageAt(text, at); err != nil {
		d.Logf("cto: the owner's message was not kept for the handover note: %v", err)
	}
}

// isClaudeCTONative tells whether a Claude Code native session id is the
// CTO's own conversation.
func (d *Daemon) isClaudeCTONative(native string) bool {
	if native == "" {
		return false
	}
	return d.claudeCTO.sessionID() == native
}

// claimedOwnerWords returns the quote when the owner typed it in any session
// (checkOwnerWords), and an error with one line when he did not. An empty
// quote claims nothing.
func (d *Daemon) claimedOwnerWords(ctx context.Context, words string) (string, error) {
	words = strings.TrimSpace(words)
	if words == "" {
		return "", nil
	}
	_, ok, err := d.checkOwnerWords(ctx, d.ctoSessionID(), words)
	if err != nil {
		return "", fmt.Errorf("owner_words %q was not found on this machine and the gateway could not be asked about the others, so nothing was applied: %w", words, err)
	}
	if !ok {
		return "", fmt.Errorf("owner_words %q was not found in what the owner typed in any session in the last %d hours, so nothing was applied. Quote his exact words, or leave owner_words out", words, int(ownerPromptWindow.Hours()))
	}
	return words, nil
}

// ctoWordsTools are the merged change tools that take owner_words next to
// reason. cto_op takes them for the op it runs, which may be an owner-value
// change such as worker_floors_set.
var ctoWordsTools = map[string]bool{
	"graph_change": true, "session_change": true, "settings_change": true,
	"mcp_change": true, "project_change": true, "cto_op": true,
}

// withCTOOwnerWords takes owner_words out of a change call and puts the
// verified quote on the context. Later layers never see the field.
func (d *Daemon) withCTOOwnerWords(ctx context.Context, name string, raw json.RawMessage) (context.Context, json.RawMessage, error) {
	if !ctoWordsTools[name] || len(raw) == 0 || string(raw) == "null" {
		return ctx, raw, nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return ctx, raw, nil
	}
	value, ok := fields["owner_words"]
	if !ok {
		return ctx, raw, nil
	}
	var words string
	if json.Unmarshal(value, &words) != nil {
		return ctx, nil, fmt.Errorf("owner_words must be a string")
	}
	delete(fields, "owner_words")
	rest, err := json.Marshal(fields)
	if err != nil {
		return ctx, nil, err
	}
	verified, err := d.claimedOwnerWords(ctx, words)
	if err != nil {
		return ctx, nil, err
	}
	if verified == "" {
		return ctx, rest, nil
	}
	return context.WithValue(ctx, verifiedWordsKey{}, verified), rest, nil
}

// onOwnerWords is the text an Inbox line adds when the change ran on the
// owner's words.
func onOwnerWords(words string) string {
	if words == "" {
		return ""
	}
	return fmt.Sprintf(" on the owner's words %q", cleanLine(words))
}
