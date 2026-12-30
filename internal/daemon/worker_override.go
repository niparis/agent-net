package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A caller cannot override agent-net's worker picker without a human
// confirming it. An agent's start that sets a selection field (harness, model,
// provider, effort, not_family, machine) goes ahead only with the owner's own
// words: a prompt he typed, an answer he gave, or a message he sent in person.
// See protocol/worker_override.go.

// ownerPromptWindow is how long a prompt of the owner counts as his words.
const ownerPromptWindow = protocol.OwnerWordsWindow

// ownerPrompts keeps what the owner typed in each session, for the last
// ownerPromptWindow. It lives in memory only and is never logged. The sources
// are: the Claude Code prompt hook (policyCall); the Claude transcripts, for
// lines queued during a turn (read at the Stop hook, at a tool call of the turn
// and at a quote check), for his answers in the question box, and after a
// restart (sweepQueuedOwnerPrompts); Codex (onUserMessage and rollout reads via
// sweepCodexOwnerPrompts); and agy (noteOwnerInput and transcript reads via
// sweepAgyOwnerPrompts). Pi and OpenCode give none: neither tells his typing
// from a program's prompt (decision 0215). A worker's session is never
// recorded. His messages from the TUI and the command line are not here: the
// gateway finds them in its store.
type ownerPrompts struct {
	mu sync.Mutex
	by map[string][]ownerPrompt
	// sweepMu serialises the transcript sweeps and guards scanned, the byte
	// offset each transcript was read up to, stopQueued and turnSweeps
	// (queued_owner_prompts.go).
	sweepMu sync.Mutex
	scanned map[string]int64
	// stopQueued is the last queued line of each session that a sweep read
	// after the first read of its transcript and that the Stop hook has not
	// taken yet. Any sweep may read a line first (the link-up refill, a quote
	// check), so the Stop hook cannot rely on its own sweep to find it.
	stopQueued map[string]queuedLine
	// turnSweeps holds the sessions with a background sweep started by a turn
	// event (sweepOnTurnEvent). The value is true when another event came while
	// that sweep ran, so it reads once more.
	turnSweeps map[string]bool
	// asked holds the IDs of the question box calls a sweep read that have no
	// result yet (claude_question_answers.go). sweepMu guards it.
	asked map[string][]askedQuestion
}

type ownerPrompt struct {
	at   time.Time
	text string
	// exact is set for the label of an option he picked (protocol.OwnerRecordMatch).
	exact bool
}

func (d *Daemon) ownerPromptNow() time.Time {
	if d.ownerPromptClock != nil {
		return d.ownerPromptClock()
	}
	return time.Now()
}

// rememberOwnerPrompt keeps a prompt the owner typed in a session. The caller
// has already dropped the turns a harness injects itself.
func (d *Daemon) rememberOwnerPrompt(session, text string) {
	d.rememberOwnerPromptAt(session, text, d.ownerPromptNow())
}

// ownerWordsText returns the prompt cut down to what may be kept as the
// owner's words: pasted blocks and system reminders removed, the parts he typed
// joined with OwnerTypedSeparator, and the result cut to the store's limit.
// Blocks are removed before the cut, so a cut can never turn text that a block
// hid into a quote. ok is false when he typed nothing outside a block.
func ownerWordsText(text string) (string, bool) {
	segments := protocol.OwnerTypedSegments(text)
	if len(segments) == 0 {
		return "", false
	}
	text = strings.Join(segments, protocol.OwnerTypedSeparator)
	if len(text) > protocol.MaxOwnerWordsBytes {
		text = strings.ToValidUTF8(text[:protocol.MaxOwnerWordsBytes], "")
	}
	return text, true
}

// rememberOwnerPromptAt is rememberOwnerPrompt for a prompt typed at a known
// time, such as one read back from a transcript. Text the harness marks as
// pasted is removed here, so every store of the owner's words holds only what
// he typed.
func (d *Daemon) rememberOwnerPromptAt(session, text string, at time.Time) {
	if text, ok := ownerWordsText(text); ok {
		d.keepOwnerWords(session, ownerPrompt{at: at, text: text})
	}
}

// rememberOwnerPick keeps the label of an option the owner picked. It stays
// whole: only the whole label counts, so nothing is cut out of it, and one over
// the store's limit is dropped rather than cut.
func (d *Daemon) rememberOwnerPick(session, label string, at time.Time) {
	if label = strings.TrimSpace(label); len(label) <= protocol.MaxOwnerWordsBytes {
		d.keepOwnerWords(session, ownerPrompt{at: at, text: label, exact: true})
	}
}

// keepOwnerWords keeps one record of the owner's words, here and at the
// gateway. A worker's turns are a brief and agent messages, so nothing of a
// worker's session is kept.
func (d *Daemon) keepOwnerWords(session string, p ownerPrompt) {
	if session == "" || p.text == "" || d.workerBySession(session) != nil {
		return
	}
	now := d.ownerPromptNow()
	if now.Sub(p.at) > ownerPromptWindow {
		return
	}
	d.keepOwnerPrompt(session, p, now)
	// The gateway keeps the words too, so a quote counts on every machine.
	// The call runs outside every lock: this runs under the sweep's lock. A
	// daemon that has not started has no gateway link.
	if d.ctoCtx == nil {
		return
	}
	d.goBackground(func() {
		ctx, cancel := context.WithTimeout(d.ctoCtx, 30*time.Second)
		defer cancel()
		if _, err := d.call(ctx, protocol.FrameOwnerWordsKeep, p.frame(session)); err != nil {
			d.Logf("owner words: not kept at the gateway: %v", err)
		}
	})
}

func (p ownerPrompt) frame(session string) protocol.OwnerWordsKeep {
	return protocol.OwnerWordsKeep{Session: session, Text: p.text, At: p.at.UnixNano(), Exact: p.exact}
}

func (d *Daemon) keepOwnerPrompt(session string, q ownerPrompt, now time.Time) {
	d.ownerPrompts.mu.Lock()
	defer d.ownerPrompts.mu.Unlock()
	if d.ownerPrompts.by == nil {
		d.ownerPrompts.by = map[string][]ownerPrompt{}
	}
	for id, list := range d.ownerPrompts.by {
		if fresh := freshPrompts(list, now); len(fresh) == 0 {
			delete(d.ownerPrompts.by, id)
		} else {
			d.ownerPrompts.by[id] = fresh
		}
	}
	list := d.ownerPrompts.by[session]
	// The hook and a transcript read can both keep one prompt: it is kept
	// once, at its latest time.
	for i, p := range list {
		if p.text == q.text && p.exact == q.exact {
			if q.at.After(p.at) {
				list[i].at = q.at
			}
			return
		}
	}
	list = append(list, q)
	if len(list) > protocol.MaxOwnerWordsPerSession {
		list = list[len(list)-protocol.MaxOwnerWordsPerSession:]
	}
	d.ownerPrompts.by[session] = list
}

// refillOwnerWords sends every prompt this machine keeps to the gateway. A
// gateway keeps the words in memory only, so after it restarts it has them
// again from the machines that reconnect. The transcripts are read first, so a
// daemon that restarted too sends what the owner typed before.
func (d *Daemon) refillOwnerWords(ctx context.Context) {
	d.sweepAllOwnerPrompts()
	now := d.ownerPromptNow()
	var keep []protocol.OwnerWordsKeep
	d.ownerPrompts.mu.Lock()
	for session, list := range d.ownerPrompts.by {
		for _, p := range freshPrompts(list, now) {
			keep = append(keep, p.frame(session))
		}
	}
	d.ownerPrompts.mu.Unlock()
	for _, k := range keep {
		if _, err := d.call(ctx, protocol.FrameOwnerWordsKeep, k); err != nil {
			d.Logf("owner words: not sent to the gateway again: %v", err)
			return
		}
	}
}

// A restarted gateway has forgotten the prompts needed by pending sends.
func (d *Daemon) refillOutboxOwnerWords(ctx context.Context) ([]queued, error) {
	items, err := d.st.outbox()
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		if item.msg.OwnerWords == "" {
			continue
		}
		if src, ok := d.localOwnerWords(item.msg.OwnerWords, item.msg.Sender); ok {
			if _, err := d.call(ctx, protocol.FrameOwnerWordsKeep, src.prompt.frame(item.msg.Sender)); err != nil {
				return nil, err
			}
		}
	}
	return items, nil
}

func freshPrompts(list []ownerPrompt, now time.Time) []ownerPrompt {
	var out []ownerPrompt
	for _, p := range list {
		if now.Sub(p.at) <= ownerPromptWindow {
			out = append(out, p)
		}
	}
	return out
}

// ownerWordsSource is the session and the time of the prompt or in-person
// message that holds a quote of the owner.
type ownerWordsSource struct {
	session string
	at      time.Time
	message bool
	// prompt is the record, set only when this machine holds it.
	prompt ownerPrompt
}

// localOwnerWords finds the quote in the prompts this machine keeps: in the
// session when one is named, else in every session. It returns the latest
// prompt that holds it.
func (d *Daemon) localOwnerWords(quote, session string) (ownerWordsSource, bool) {
	if session != "" {
		// A prompt whose transcript entry was missing when the wait ended
		// may have one now. Read it again before matching.
		d.resolvePendingOwnerWords(session)
		// Text typed while a Claude turn runs fires no prompt hook, and an
		// unsubscribed Codex terminal emits no item/started to the adapter:
		// read the transcript or rollout now, when it is needed.
		d.sweepOwnerPrompts(session)
	} else {
		d.sweepAllOwnerPrompts()
	}
	now := d.ownerPromptNow()
	d.ownerPrompts.mu.Lock()
	defer d.ownerPrompts.mu.Unlock()
	var best ownerWordsSource
	found := false
	for id, list := range d.ownerPrompts.by {
		if session != "" && id != session {
			continue
		}
		for _, p := range freshPrompts(list, now) {
			if (!found || p.at.After(best.at)) && protocol.OwnerRecordMatch(quote, p.text, p.exact) {
				best, found = ownerWordsSource{session: id, at: p.at, prompt: p}, true
			}
		}
	}
	return best, found
}

// findOwnerWords finds the quote in what the owner typed, or in a message he
// sent in person, in the last ownerPromptWindow: first in the
// caller's session, then in any session of this machine, then in the gateway's
// store of every machine.
func (d *Daemon) findOwnerWords(ctx context.Context, caller, quote string) (ownerWordsSource, bool) {
	src, ok, err := d.checkOwnerWords(ctx, caller, quote)
	if err != nil {
		d.Logf("owner words: the gateway could not look up the quote: %v", err)
		return ownerWordsSource{}, false
	}
	return src, ok
}

// checkOwnerWords is findOwnerWords with the gateway error kept. A caller that
// reports "not typed" must know the gateway could not be asked, because the
// owner may have typed the words on another machine. A quote outside the
// length limits is not looked up anywhere.
func (d *Daemon) checkOwnerWords(ctx context.Context, caller, quote string) (ownerWordsSource, bool, error) {
	if !protocol.OwnerWordsQuoteFits(quote) {
		return ownerWordsSource{}, false, nil
	}
	if src, ok := d.localOwnerWords(quote, caller); ok {
		return src, true, nil
	}
	if src, ok := d.localOwnerWords(quote, ""); ok {
		return src, true, nil
	}
	data, err := d.call(ctx, protocol.FrameOwnerWordsFind, protocol.OwnerWordsFind{Quote: quote, Caller: caller})
	if err != nil {
		return ownerWordsSource{}, false, err
	}
	var found protocol.OwnerWordsFound
	if err := json.Unmarshal(data, &found); err != nil {
		return ownerWordsSource{}, false, err
	}
	if !found.Found || found.Session == "" {
		return ownerWordsSource{}, false, nil
	}
	at := time.Unix(0, found.At)
	if d.ownerPromptNow().Sub(at) > ownerPromptWindow {
		return ownerWordsSource{}, false, nil
	}
	return ownerWordsSource{session: found.Session, at: at, message: found.Source == protocol.OwnerWordsSourceMessage}, true, nil
}

// checkOverride decides what a start with selection fields needs. It clears
// owner_words and reason from the request: they stop here. For a caller that
// sets a selection field it returns:
//   - selection SelectionOwnerWords when the quote is in the owner's own words,
//     with the receipt that names where he typed them: the start goes ahead;
//   - hold true with the caller's reason when the owner must approve it;
//   - no hold for the owner's own command line and TUI.
func (d *Daemon) checkOverride(ctx context.Context, caller string, p *protocol.WorkerStartRequest, callerIsAgent bool) (selection string, hold bool, reason, receipt string) {
	words, why := strings.TrimSpace(p.OwnerWords), strings.TrimSpace(p.Reason)
	p.OwnerWords, p.Reason = "", ""
	if !callerIsAgent || d.cfg.testOpenSelection {
		return "", false, "", ""
	}
	fields := p.SelectionFields()
	if len(fields) == 0 {
		return "", false, "", ""
	}
	if words != "" {
		if src, ok := d.findOwnerWords(ctx, caller, words); ok {
			name := d.sessionName(ctx, src.session)
			if src.message {
				d.Logf("worker.owner_words project=%s sent_to=%s", p.Project, src.session)
				return protocol.SelectionOwnerWords, false, "", protocol.OwnerWordsMessageReceipt(name, src.at)
			}
			d.Logf("worker.owner_words project=%s typed_in=%s", p.Project, src.session)
			return protocol.SelectionOwnerWords, false, "", protocol.OwnerWordsReceipt(name, src.at)
		}
	}
	if why == "" {
		why = "the caller did not say why"
	}
	return "", true, why, ""
}

func fieldNames(fields []string) []string {
	out := make([]string, len(fields))
	for i, f := range fields {
		out[i], _, _ = strings.Cut(f, "=")
	}
	return out
}
