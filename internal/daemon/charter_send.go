package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"github.com/niparis/agent-net/internal/protocol"
)

// The charter block of a Claude Code session. Every hook answer stays in the
// transcript, so the full block is sent once and only again when its text
// changes or a compaction may have dropped it. The state is per session and
// lives here, in the daemon, not in the session: the hook process is short.
// The charter hash is kept in daemon.db so a restart does not send it again.
type charterSendState struct {
	// st and logf are set once at start. A nil st keeps the state in memory.
	st   *state
	logf func(format string, args ...any)
	mu   sync.Mutex
	// sent is, per session, the charter hash last sent.
	sent map[string]charterSent
	// writes keeps the rows in the order of the changes to sent.
	writes writeOrder
}

type charterSent struct {
	charter string
	notes   string
}

// charterHash ignores neighbour updates, which do not change the charter.
func charterHash(charter string) string {
	lines := strings.Split(charter, "\n")
	filtered := lines[:0]
	for _, line := range lines {
		if !strings.HasPrefix(line, "Neighbours: ") {
			filtered = append(filtered, line)
		}
	}
	sum := sha256.Sum256([]byte(strings.Join(filtered, "\n")))
	return hex.EncodeToString(sum[:])
}

// persisted says whether the state of a session lives in daemon.db. The Claude
// CTO conversation does not: its start block comes with its launch (seed).
func persisted(sid string) bool { return !strings.HasPrefix(sid, ctoTurnKeyPrefix) }

// saveLocked takes the write of a session's row after a send. The caller holds
// c.mu and runs the result without it: no lock is held across the database.
func (c *charterSendState) saveLocked(sid string, sent charterSent) (write func()) {
	if c.st == nil || !persisted(sid) {
		return func() {}
	}
	return c.writes.next(func() {
		if err := c.st.saveCharterSent(sid, sent.charter, sent.notes); err != nil && c.logf != nil {
			c.logf("charter state write for %s failed: %v", sid, err)
		}
	})
}

// take says whether this turn gets the block. changed is true when a block
// was sent before and its text is now different; the caller then puts the one
// change line before the new text. The first send is not a change.
func (c *charterSendState) take(sid, charter string) (send, changed bool) {
	hash := charterHash(charter)
	c.mu.Lock()
	prev, have := c.sent[sid]
	if have && prev.charter == hash {
		c.mu.Unlock()
		return false, false
	}
	changed = have && prev.charter != ""
	prev.charter = hash
	if c.sent == nil {
		c.sent = map[string]charterSent{}
	}
	c.sent[sid] = prev
	write := c.saveLocked(sid, prev)
	c.mu.Unlock()
	write()
	return true, changed
}

// compacted makes the block due again for the next prompt.
// The empty entry also keeps seed from taking that prompt for a launch. The
// caller runs the result, which clears the row so a restart before the prompt
// still sends them.
func (c *charterSendState) compacted(sid string) (write func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sent == nil {
		c.sent = map[string]charterSent{}
	}
	c.sent[sid] = charterSent{}
	if c.st == nil || !persisted(sid) {
		return func() {}
	}
	return c.writes.next(func() {
		if err := c.st.clearCharterSent(sid); err != nil && c.logf != nil {
			c.logf("charter state clear for %s failed: %v", sid, err)
		}
	})
}

// compactionCall serves MethodCompaction. Only the Claude Code hook (the
// command line) may say that a session compacted. A session this daemon does
// not know is ignored: the hook never fails a session.
func (lc *localConn) compactionCall(ctx context.Context, client string, raw json.RawMessage) (any, error) {
	if client != "cli" {
		return nil, errors.New("compaction is for the Claude Code hook")
	}
	var p protocol.CompactionRequest
	if json.Unmarshal(raw, &p) != nil || p.NativeID == "" || (p.Harness != "" && p.Harness != "claude") {
		return nil, errors.New("bad compaction params")
	}
	d := lc.d
	if p.StartRef != "" {
		d.claimClaudeHookStart("PostCompact", p.StartRef, p.NativeID, "", lc.peerPID)
	}
	// The CTO's Claude conversation is not in d.sessions. Only its own native
	// ID resets its block.
	if d.isClaudeCTONative(p.NativeID) {
		d.writeLater(d.charterSends.compacted(ctoTurnKey(p.NativeID)))
		return struct{}{}, nil
	}
	locked := phasesOf(ctx).begin("lock")
	var sid string
	d.mu.Lock()
	if ls := d.sessions[key("claude", p.NativeID)]; ls != nil {
		sid = ls.sessionID
	}
	d.mu.Unlock()
	locked()
	if sid != "" {
		d.writeLater(d.charterSends.compacted(sid))
	}
	return struct{}{}, nil
}

// charterBlockForTurn returns the charter text the Claude Code hook prints
// this turn, or "" when the block is already in the transcript. An empty
// charter changes no state.
func (d *Daemon) charterBlockForTurn(sid, charter string) string {
	if charter == "" {
		return ""
	}
	send, changed := d.charterSends.take(sid, charter)
	if !send {
		return ""
	}
	if changed {
		return protocol.CharterChangedNotice + "\n" + charter
	}
	return charter
}

// The CTO gets its charter at launch. Its hook sends changes and restores the
// charter after compaction. State is kept separately for each conversation.

// ctoTurnKey is the charter state key of a CTO conversation. It cannot be a
// gateway session ID.
const ctoTurnKeyPrefix = "claude-cto\x00"

func ctoTurnKey(native string) string { return ctoTurnKeyPrefix + native }

// seed records a block as already sent, for a conversation that got it in its
// launch system prompt. It is false when the conversation has state already
// or has compacted since the daemon started: then the block is due as usual.
func (c *charterSendState) seed(sid, charter string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, have := c.sent[sid]; have {
		return false
	}
	sent := charterSent{charter: charterHash(charter)}
	if c.sent == nil {
		c.sent = map[string]charterSent{}
	}
	c.sent[sid] = sent
	return true
}

// ctoBlockForTurn is the start block text the Claude CTO's prompt hook prints
// this turn, or "" when its conversation has the current one. The block is the
// CTO's charter, read through context.get. The first
// prompt the daemon sees of a conversation only records the block: the launch
// put it in the system prompt.
// A read that fails sends nothing and changes no state, so a gateway that is
// down never looks like a removed charter.
func (d *Daemon) ctoBlockForTurn(ctx context.Context, native string) string {
	// The hook gives up after 3 seconds, so every read shares one short budget.
	ctx, cancel := context.WithTimeout(ctx, policyCallTimeout)
	defer cancel()
	var got protocol.PolicyGot
	if sid := d.ctoSessionID(); sid != "" {
		raw, err := d.call(ctx, "context.get", protocol.PolicyGet{SessionID: sid})
		if err != nil || json.Unmarshal(raw, &got) != nil {
			return ""
		}
	}
	key := ctoTurnKey(native)
	if d.charterSends.seed(key, got.Charter) {
		return ""
	}
	return d.charterBlockForTurn(key, got.Charter)
}

// charterPlan is what an agy turn sends of its session's charter, and
// the state that records it. The state is recorded only once the hook's reply is
// written (record), so a reply that never reached agy does not count as sent.
type charterPlan struct {
	sid  string
	text string
	next charterSent
}

// planSend works out what a turn sends but records nothing until the reply is sent.
func (c *charterSendState) planSend(sid, charter string) charterPlan {
	c.mu.Lock()
	prev := c.sent[sid]
	c.mu.Unlock()
	next := prev
	var parts []string
	if charter != "" {
		hash := charterHash(charter)
		if prev.charter != hash {
			if prev.charter != "" {
				parts = append(parts, protocol.CharterChangedNotice)
			}
			parts = append(parts, charter)
			next.charter = hash
		}
	}
	return charterPlan{sid: sid, text: strings.Join(parts, "\n"), next: next}
}

// record takes the state of a sent plan and returns its row write, which the
// caller runs without c.mu and without any adapter lock.
func (c *charterSendState) record(p charterPlan) (write func()) {
	if p.text == "" {
		return func() {}
	}
	c.mu.Lock()
	if c.sent == nil {
		c.sent = map[string]charterSent{}
	}
	c.sent[p.sid] = p.next
	write = c.saveLocked(p.sid, p.next)
	c.mu.Unlock()
	return write
}
