package daemon

import (
	"context"
	"crypto/sha256"
	"strings"
	"sync"
	"unicode/utf8"
)

// Owner words in agy. Every agy hook carries lastUserInput, the conversation's
// last user turn (decision 0049). A prompt the owner types is read from there.
// agent-net also puts text into agy as user turns: it types peer messages into
// the idle pane, injects them at PreInvocation and returns them as a Stop
// continuation. That text is not the owner's, so what agent-net sent is
// recorded and refused when it comes back as the last user input.

const (
	// agyAgentTextKeep is how many recent agent-net texts are kept per
	// conversation, and agyAgentTextPrefix how much of each. A longer text is
	// matched by its start, so a message of any size costs a fixed amount.
	agyAgentTextKeep   = 16
	agyAgentTextPrefix = 256
)

// agyOwnerInputs is the state of the owner-input check. Its lock is a leaf.
type agyOwnerInputs struct {
	mu sync.Mutex
	// sent is what agent-net recently put into each conversation.
	sent map[string][]agyAgentText
	// seen is the last input read for each conversation, so the same input on
	// every hook of a turn is one prompt.
	seen map[string]string
	// logged is a hash of the last input whose drop was logged for each
	// conversation, so the hooks of one turn write one line, not one per hook.
	// A hash keeps no text.
	logged map[string][sha256.Size]byte
}

type agyAgentText struct {
	text  string
	whole bool // text is the whole message, not its first agyAgentTextPrefix bytes
}

func (o *agyOwnerInputs) noteAgentText(conv, text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	t := agyAgentText{text: text, whole: true}
	if len(text) > agyAgentTextPrefix {
		t = agyAgentText{text: strings.ToValidUTF8(text[:agyAgentTextPrefix], "")}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.sent == nil {
		o.sent = map[string][]agyAgentText{}
	}
	list := append(o.sent[conv], t)
	if len(list) > agyAgentTextKeep {
		list = list[len(list)-agyAgentTextKeep:]
	}
	o.sent[conv] = list
}

// fromAgentNet is true for an input that agent-net sent, or that carries its
// marker. input is trimmed. The caller holds o.mu.
func (o *agyOwnerInputs) fromAgentNet(conv, input string) bool {
	if strings.Contains(input, "[agent-net]") {
		return true
	}
	for _, t := range o.sent[conv] {
		if t.whole && input == t.text || !t.whole && strings.Contains(input, t.text) {
			return true
		}
	}
	return false
}

// noteDroppedInput logs why a hook's last user input is not the owner's words.
// The hooks of one turn report the same input one after another, so it logs
// that input once. It never logs the text.
func (a *agyAdapter) noteDroppedInput(conv, input, reason string) {
	sum := sha256.Sum256([]byte(input))
	a.owner.mu.Lock()
	if a.owner.logged[conv] == sum {
		a.owner.mu.Unlock()
		return
	}
	if a.owner.logged == nil {
		a.owner.logged = map[string][sha256.Size]byte{}
	}
	a.owner.logged[conv] = sum
	a.owner.mu.Unlock()
	a.d.Logf("agy: dropped owner input in conversation %s: %s", conv, reason)
}

// noteOwnerInput reads the last user input a hook of a bound interactive
// session reported. A new input the owner typed is kept as his words and ends
// the session's wait, as a Claude prompt does. The caller has checked that the
// hook comes from the session's own process.
//
// An input is read once. When the session is not known yet (its first prompt
// can reach the daemon before discovery), it stays unread and the next hook
// of the turn, which reports it again, tries again.
func (a *agyAdapter) noteOwnerInput(conv, input string) {
	input = strings.TrimSpace(input)
	if input == "" || !utf8.ValidString(input) {
		return
	}
	d := a.d
	a.owner.mu.Lock()
	if a.owner.seen[conv] == input {
		a.owner.mu.Unlock()
		return
	}
	a.owner.mu.Unlock()
	d.mu.Lock()
	ls := d.sessions[key("agy", conv)]
	d.mu.Unlock()
	if ls == nil {
		a.noteDroppedInput(conv, input, "the session is not known yet")
		return
	}
	sid := d.currentSessionID(ls)
	if sid == "" {
		a.noteDroppedInput(conv, input, "the session has no ID yet")
		return
	}
	a.owner.mu.Lock()
	if a.owner.seen == nil {
		a.owner.seen = map[string]string{}
	}
	a.owner.seen[conv] = input
	fromAgentNet := a.owner.fromAgentNet(conv, input)
	a.owner.mu.Unlock()
	// A worker is run by agent-net: its input is a brief, not the owner.
	reason := ""
	switch {
	case fromAgentNet:
		reason = "agent-net sent it"
	case d.agyWorkerConversation(conv) || d.workerBySession(sid) != nil:
		reason = "a worker conversation"
	case !isHumanClaudePrompt(input):
		reason = "not a human prompt"
	}
	if reason != "" {
		a.noteDroppedInput(conv, input, reason)
		return
	}
	d.rememberOwnerPrompt(sid, input)
	// ownerTyped calls the gateway, and the caller holds the adapter's lock.
	d.goBackground(func() { d.ownerTyped(context.Background(), ls, sid, input) })
}
