package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/niparis/agent-net/internal/markers"
)

// Owner words in agy come from two places:
//   - lastUserInput on each agy hook (decision 0049), read by noteOwnerInput;
//   - the conversation's transcript_full.jsonl file, read back by
//     sweepAgyOwnerPrompts after a daemon restart (since the in-memory store
//     and sent list are lost on restart).
//
// agent-net also puts text into agy as user turns: it types peer messages into
// the idle pane, injects them at PreInvocation, returns them as a Stop
// continuation, and passes a start prompt or non-owner first message on launch.
// While running, what agent-net sent is recorded in o.sent and refused when it
// comes back. After a restart, o.sent is empty, so sweepAgyOwnerPrompts drops
// any turn carrying an agent-net marker, any worker conversation, and any turn
// failing the human-prompt check.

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

// hasAgentNetMarker reports whether text carries an agent-net framing marker
// such as "[agent-net]", "[agent-net worker notice]" or "[agent-net step task]".
func hasAgentNetMarker(text string) bool {
	return markers.Pattern.MatchString(text)
}

// fromAgentNet is true for an input that agent-net sent, or that carries its
// marker. input is trimmed. The caller holds o.mu.
func (o *agyOwnerInputs) fromAgentNet(conv, input string) bool {
	if hasAgentNetMarker(input) {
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

var (
	agyUserInputMark   = []byte(`"USER_INPUT"`)
	agyUserExplicit    = []byte(`"USER_EXPLICIT"`)
	agyUserRequestOpen = "<USER_REQUEST>"
	agyUserRequestEnd  = "</USER_REQUEST>"
)

// agyNativeOf names the agy conversation behind a network session, or "" when
// it is not an agy session of this daemon.
func (d *Daemon) agyNativeOf(session string) string {
	if session == "" {
		return ""
	}
	if ls := d.sessionByID(session); ls != nil {
		if info := d.infoOf(ls); info.Harness == "agy" {
			return info.NativeID
		}
	}
	return ""
}

// agyTranscriptPath returns the full transcript JSONL file for an agy
// conversation. It reads transcript_full.jsonl because transcript.jsonl
// truncates long content fields.
func (d *Daemon) agyTranscriptPath(native string) string {
	if native == "" || native == "." || native == ".." || strings.ContainsAny(native, `/\`) {
		return ""
	}
	return filepath.Join(home(), ".gemini", "antigravity-cli", "brain", native, ".system_generated", "logs", "transcript_full.jsonl")
}

// unwrapAgyUserRequest returns the text inside agy's leading
// <USER_REQUEST>...</USER_REQUEST> wrapper. The inner text may itself mention
// <USER_REQUEST>, so it closes at the last </USER_REQUEST>.
func unwrapAgyUserRequest(content string) (string, bool) {
	if !strings.HasPrefix(content, agyUserRequestOpen) {
		return "", false
	}
	rest := content[len(agyUserRequestOpen):]
	end := strings.LastIndex(rest, agyUserRequestEnd)
	if end < 0 {
		return "", false
	}
	return rest[:end], true
}

// agyTranscriptUserMessage parses one transcript_full.jsonl line and returns
// the owner's typed text and time when the line is a USER_EXPLICIT USER_INPUT
// turn wrapped in <USER_REQUEST>...</USER_REQUEST> that carries no agent-net
// marker and passes the human-prompt check.
func agyTranscriptUserMessage(line []byte) (string, time.Time, bool) {
	if !bytes.Contains(line, agyUserInputMark) || !bytes.Contains(line, agyUserExplicit) {
		return "", time.Time{}, false
	}
	var e struct {
		Source    string `json:"source"`
		Type      string `json:"type"`
		CreatedAt string `json:"created_at"`
		Content   string `json:"content"`
	}
	if json.Unmarshal(line, &e) != nil || e.Source != "USER_EXPLICIT" || e.Type != "USER_INPUT" {
		return "", time.Time{}, false
	}
	text, ok := unwrapAgyUserRequest(e.Content)
	if !ok {
		return "", time.Time{}, false
	}
	text = strings.TrimSpace(text)
	if text == "" || !utf8.ValidString(text) || hasAgentNetMarker(text) || !isHumanClaudePrompt(text) {
		return "", time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, e.CreatedAt)
	if err != nil {
		return "", time.Time{}, false
	}
	return text, at, true
}

// sweepAgyOwnerPrompts reads new USER_EXPLICIT USER_INPUT turns from an agy
// session's transcript_full.jsonl into memory and sends them to the gateway. It
// uses the same rules as noteOwnerInput (except that after a restart o.sent is
// empty) and never writes owner words to disk.
func (d *Daemon) sweepAgyOwnerPrompts(session string) {
	native := d.agyNativeOf(session)
	if native == "" || d.agyWorkerConversation(native) || d.workerBySession(session) != nil {
		return
	}
	path := d.agyTranscriptPath(native)
	if path == "" {
		return
	}
	now := d.ownerPromptNow()
	type foundPrompt struct {
		text string
		at   time.Time
	}
	var found []foundPrompt
	d.ownerPrompts.sweepMu.Lock()
	off, primed := d.ownerPrompts.scanned[path]
	end, err := readTranscriptFrom(path, off, primed, now.Add(-ownerPromptWindow), func(line []byte) {
		if text, at, ok := agyTranscriptUserMessage(line); ok && now.Sub(at) <= ownerPromptWindow {
			found = append(found, foundPrompt{text: text, at: at})
		}
	})
	if err != nil {
		d.ownerPrompts.sweepMu.Unlock()
		return
	}
	if d.ownerPrompts.scanned == nil {
		d.ownerPrompts.scanned = map[string]int64{}
	}
	d.ownerPrompts.scanned[path] = end
	d.ownerPrompts.sweepMu.Unlock()
	a, _ := d.adapters["agy"].(*agyAdapter)
	for _, p := range found {
		if a != nil {
			a.owner.mu.Lock()
			sent := a.owner.fromAgentNet(native, p.text)
			a.owner.mu.Unlock()
			if sent {
				continue
			}
		}
		d.rememberOwnerPromptAt(session, p.text, p.at)
	}
}
