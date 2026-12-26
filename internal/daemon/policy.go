package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The per-turn policy call (decision 0014). A harness adapter asks for the
// context of its session on every turn (MethodPolicy). The daemon asks the
// gateway (policy.get) and keeps the answer for policyTTL, so a turn costs one
// local call. The gateway pushes every change of the policy's inputs as a
// charter.changed frame (charterEpoch): charter text, scopes and edges, and a
// session's agent, project, node or archive state or an agent's lead (only when
// the value really changed). The daemon also bumps the epoch on a settings
// sync, and drops one session's entry when its own agent or notes change. So
// the epoch keeps the answer fresh. The TTL is only a safety net for the one
// input with no push: a note written by another daemon's session or the owner.

const (
	policyTTL = time.Minute
	// policyStale is how long the last good answer is used when the gateway
	// cannot be reached, so a gateway restart does not drop the policy.
	policyStale = 10 * time.Minute
	// policyCallTimeout bounds one call to the gateway on the per-turn path.
	policyCallTimeout = 2 * time.Second
)

type policyEntry struct {
	at    time.Time
	epoch uint64
	got   protocol.PolicyGot
}

type policyState struct {
	mu    sync.Mutex
	cache map[string]policyEntry
	// now is replaced in tests.
	now func() time.Time
}

func (p *policyState) clock() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *policyState) forget(sid string) {
	p.mu.Lock()
	delete(p.cache, sid)
	p.mu.Unlock()
}

// forgetSession drops what is kept for one session after this daemon changed
// an input of its policy (its agent, its notes). The scopes are kept apart from
// the turn policy, so both go.
func (d *Daemon) forgetSession(sid string) {
	d.policy.forget(sid)
	d.scopes.mu.Lock()
	delete(d.scopes.cache, sid)
	d.scopes.mu.Unlock()
}

// policyOf returns the gateway's answer for a session of this machine.
func (d *Daemon) policyOf(ctx context.Context, sid string) (protocol.PolicyGot, bool) {
	p := &d.policy
	now := p.clock()
	// An answer is used only in the charter epoch it was read in, so a charter
	// change the gateway announced is read again on the next turn.
	epoch := d.charterEpoch.Load()
	p.mu.Lock()
	e, have := p.cache[sid]
	p.mu.Unlock()
	if have && e.epoch == epoch && now.Sub(e.at) < policyTTL {
		return e.got, true
	}
	cctx, cancel := context.WithTimeout(ctx, policyCallTimeout)
	defer cancel()
	raw, err := d.call(cctx, "policy.get", protocol.PolicyGet{SessionID: sid})
	var got protocol.PolicyGot
	if err == nil {
		err = json.Unmarshal(raw, &got)
	}
	if err == nil {
		// The node's charter travels with the policy answer, so a harness hook
		// asks once per turn (decision 0022).
		charter, ok := d.sessionContext(ctx, sid, got.Project)
		if !ok {
			got.Charter = ""
			if have {
				got.Charter = e.got.Charter
			}
			return got, true
		}
		got.Charter = joinCharter(charter, got.Charter)
	}
	if err != nil {
		if have && now.Sub(e.at) < policyStale {
			return e.got, true
		}
		return got, false
	}
	p.mu.Lock()
	if p.cache == nil {
		p.cache = map[string]policyEntry{}
	}
	p.cache[sid] = policyEntry{at: now, epoch: epoch, got: got}
	p.mu.Unlock()
	return got, true
}

// PolicyHookState is the file where setup records that the owner agreed to the
// Claude Code policy hook (internal/setup/policyhook.go writes it).
func PolicyHookStatePath() string { return filepath.Join(ConfigDir(), "claude-policy-hook.json") }

// policyHookInstalled tells whether setup added the Claude Code policy hook.
func policyHookInstalled() bool {
	b, err := os.ReadFile(PolicyHookStatePath())
	if err != nil {
		return false
	}
	var st struct {
		Installed bool `json:"installed"`
	}
	return json.Unmarshal(b, &st) == nil && st.Installed
}

// policyResult turns the gateway's answer into what the adapter needs: the
// charter context.
func (d *Daemon) policyResult(got protocol.PolicyGot) protocol.PolicyResult {
	return protocol.PolicyResult{Charter: got.Charter}
}

// policyCall serves MethodPolicy. A plugin or MCP client asks for its own
// session. The command line (the Claude Code hook) names the session it runs
// for; it can only read the policy of a session of this daemon.
func (lc *localConn) policyCall(ctx context.Context, client string, ls *localSession, raw json.RawMessage) (any, error) {
	var p protocol.PolicyRequest
	if json.Unmarshal(raw, &p) != nil {
		return nil, errors.New("bad policy params")
	}
	d := lc.d
	if client == "cli" && p.Harness == "claude" && (p.StartRef != "" || p.Event == "SessionStart") {
		event := p.Event
		if event == "" {
			event = "UserPromptSubmit"
		}
		d.claimClaudeHookStart(event, p.StartRef, p.NativeID, "", lc.peerPID)
		if p.Event == "SessionStart" {
			return protocol.PolicyResult{}, nil
		}
	}
	// The CTO's Claude conversation is kept out of d.sessions, so its hook
	// has a path of its own.
	if client == "cli" && p.Harness == "claude" && d.isClaudeCTONative(p.NativeID) {
		return d.claudeCTOTurn(ctx, p), nil
	}
	if client == "cli" {
		d.mu.Lock()
		ls = d.sessions[key(p.Harness, p.NativeID)]
		d.mu.Unlock()
		if ls == nil || p.NativeID == "" {
			return protocol.PolicyResult{}, nil // not a session of this daemon: silent
		}
	} else if ls == nil {
		return nil, errors.New("this method needs a bound session")
	}
	sid := d.currentSessionID(ls)
	if sid == "" {
		return protocol.PolicyResult{}, nil
	}
	// A prompt whose entry was missing when its wait ended may have one now.
	// Keep the words before the next check.
	d.resolvePendingOwnerWords(sid)
	if p.Event == "Stop" {
		d.ownerTypedWhileBusy(ctx, ls, sid)
		return protocol.PolicyResult{}, nil
	}
	notice := ""
	if d.infoOf(ls).ToolsVersion == protocol.ToolsDisconnected {
		notice = protocol.ToolsDisconnectedNotice
	}
	if client == "cli" && p.Harness == "claude" && isHumanClaudePrompt(p.Prompt) {
		d.whenClaudeOwnerPrompt(ctx, p, func(ctx context.Context, owner bool) {
			text := ""
			if owner {
				text = p.Prompt
			} else {
				// The entry was missing or named no origin. Keep the prompt
				// for a later transcript read: a loaded machine can write the
				// entry after the wait, and a human entry then makes it words.
				d.notePendingOwnerWords(sid, p)
			}
			d.ownerTyped(ctx, ls, sid, text)
		})
	}
	got, ok := d.policyOf(ctx, sid)
	if !ok {
		return protocol.PolicyResult{Notice: notice}, nil
	}
	res := d.policyResult(got)
	res.Notice = notice
	// A Claude Code hook answer is kept in the transcript. Send the full
	// charter block once, again when it changed, and again after a compaction.
	// Pi and OpenCode put it into the system prompt of each request, which does
	// not accumulate, so they keep getting it every turn.
	if client == "cli" && p.Harness == "claude" {
		res.Charter = d.charterBlockForTurn(sid, res.Charter)
	}
	return res, nil
}

// claudeCTOTurn serves the Claude Code hook of the CTO's own conversation.
// What the owner types in its pane is the words he gives the CTO. The answer
// carries the CTO's start block when its conversation does not have the
// current one (charter_send.go).
func (d *Daemon) claudeCTOTurn(ctx context.Context, p protocol.PolicyRequest) protocol.PolicyResult {
	// A prompt whose entry was missing when its wait ended may have one now.
	d.resolvePendingOwnerWords(d.ctoSessionID())
	if p.Event == "Stop" {
		// The CTO's turn ended: what the owner queued during it goes to the gateway.
		d.keepQueuedAtTurnEnd(d.ctoSessionID())
		return protocol.PolicyResult{}
	}
	if p.Event != "" {
		return protocol.PolicyResult{}
	}
	if isHumanClaudePrompt(p.Prompt) {
		d.whenClaudeOwnerPrompt(ctx, p, func(_ context.Context, owner bool) {
			if owner {
				d.rememberCTOOwnerPrompt(p.Prompt)
				return
			}
			// The entry was missing or named no origin. Keep the prompt for a
			// later transcript read, as the ordinary branch does: a loaded
			// machine can write the entry after the wait, and a human entry
			// then makes it the owner's words to the CTO.
			d.notePendingOwnerWords(d.ctoSessionID(), p)
		})
	}
	return protocol.PolicyResult{Charter: d.ctoBlockForTurn(ctx, p.NativeID)}
}

// isHumanClaudePrompt is true for text the owner may have typed. Claude delivers
// peer messages, task notifications, reminders, scheduled turns and
// autonomous-loop turns through the same prompt hook. A marker at the start of
// the raw prompt is an injected turn whatever tags follow, so that check runs
// before any block is removed: a forged closing tag would otherwise drop the
// marker with the text before it. A reminder that Claude Code appends after
// the owner's text does not hide that text, so reminders are removed before
// the marker check for the rest of the prompt. A scheduled turn carries no
// marker, so whenClaudeOwnerPrompt reads its transcript entry as well.
//
// A reminder at the start with typed text after it is refused. Its words are
// lost, which is safe: losing words never makes pasted or peer text typed.
func isHumanClaudePrompt(prompt string) bool {
	if protocol.StartsInjectedClaudeTurn(prompt) {
		return false
	}
	prompt = protocol.WithoutSystemReminders(prompt)
	return strings.TrimSpace(prompt) != "" && !protocol.InjectedClaudePrompt(prompt)
}

func (d *Daemon) recordOwnerOpen(ctx context.Context, id string) {
	_, _ = d.call(ctx, "session.owner_use", map[string]any{"owner": d.ownerSessionID(), "session_id": id})
}

// ownerTyped is the owner's own prompt in a session (a typed line, not a peer
// message), whichever harness reported it. text is what he typed, when the
// harness reports it: it is kept as his words, and it answers the session.
func (d *Daemon) ownerTyped(ctx context.Context, ls *localSession, sid, text string) {
	d.rememberOwnerPrompt(sid, text)
	d.ownerAnswered(ctx, ls, sid, text)
}

// ownerAnswered is ownerTyped for words that are already kept. Whatever the
// session waited for is answered or overtaken: the wait ends here, and the
// gateway closes the session's open question and approval items and keeps text
// as his answer. A pasted block is removed first, so agent text he pasted never
// becomes his answer.
func (d *Daemon) ownerAnswered(ctx context.Context, ls *localSession, sid, text string) {
	d.setWaiting(ls, nil)
	_, _ = d.call(ctx, "session.owner_use", map[string]any{"session_id": sid, "prompt": true,
		"text": strings.Join(protocol.OwnerTypedSegments(text), " ")})
}
