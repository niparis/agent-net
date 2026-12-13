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
// The charter and notes hashes share one row in daemon.db, so a daemon
// restart, which every release causes, does not send them again.
type charterSendState struct {
	// st and logf are set once at start. A nil st keeps the state in memory.
	st   *state
	logf func(format string, args ...any)
	mu   sync.Mutex
	// sent is, per session, the charter and notes hashes last sent.
	sent map[string]charterSent
}

type charterSent struct {
	charter string
	notes   string
}

// charterHash is the hash of the charter text without the change line.
func charterHash(charter string) string {
	sum := sha256.Sum256([]byte(charter))
	return hex.EncodeToString(sum[:])
}

// persisted says whether the state of a session lives in daemon.db. The Claude
// CTO conversation does not: its start block comes with its launch (seed).
func persisted(sid string) bool { return !strings.HasPrefix(sid, ctoTurnKeyPrefix) }

// save writes the row of a session after a send. It runs outside c.mu: no lock
// is held across the database.
func (c *charterSendState) save(sid string, sent charterSent) {
	if c.st == nil || !persisted(sid) {
		return
	}
	if err := c.st.saveCharterSent(sid, sent.charter, sent.notes); err != nil && c.logf != nil {
		c.logf("charter state write for %s failed: %v", sid, err)
	}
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
	c.mu.Unlock()
	c.save(sid, prev)
	return true, changed
}

// compacted makes the block and the notes line due again for the next prompt.
// The empty entry also keeps seed from taking that prompt for a launch, and
// the row is cleared so a restart before the prompt still sends them.
func (c *charterSendState) compacted(sid string) {
	c.mu.Lock()
	if c.sent == nil {
		c.sent = map[string]charterSent{}
	}
	c.sent[sid] = charterSent{}
	c.mu.Unlock()
	if c.st != nil && persisted(sid) {
		if err := c.st.clearCharterSent(sid); err != nil && c.logf != nil {
			c.logf("charter state clear for %s failed: %v", sid, err)
		}
	}
}

// compactionCall serves MethodCompaction. Only the Claude Code hook (the
// command line) may say that a session compacted. A session this daemon does
// not know is ignored: the hook never fails a session.
func (lc *localConn) compactionCall(client string, raw json.RawMessage) (any, error) {
	if client != "cli" {
		return nil, errors.New("compaction is for the Claude Code hook")
	}
	var p protocol.CompactionRequest
	if json.Unmarshal(raw, &p) != nil || p.NativeID == "" || (p.Harness != "" && p.Harness != "claude") {
		return nil, errors.New("bad compaction params")
	}
	d := lc.d
	// The CTO's Claude conversation is not in d.sessions. Only its own native
	// ID resets its block.
	if d.isClaudeCTONative(p.NativeID) {
		d.charterSends.compacted(ctoTurnKey(p.NativeID))
		return struct{}{}, nil
	}
	d.mu.Lock()
	ls := d.sessions[key("claude", p.NativeID)]
	d.mu.Unlock()
	if ls == nil {
		return struct{}{}, nil
	}
	if sid := d.currentSessionID(ls); sid != "" {
		d.charterSends.compacted(sid)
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

// ctoNoStandingOrders stands for an empty order list, so removing the last
// order is a change the CTO is told about.
const ctoNoStandingOrders = "[agent-net] The owner has no standing orders now."

// The Claude CTO gets its start block (its charter, note titles, standing orders
// and handover pointer) in the system prompt at launch. A compaction keeps that
// text as it was, and a change to the charter or the orders never reaches it.
// Its prompt hook therefore sends the current block in the same form a coding
// session gets its charter and notes: once on the first prompt after a
// compaction, and again when the charter or the rest of the block changes. The
// state is per conversation, so a new conversation, whose system prompt is new,
// starts from its launch.

// ctoTurnKey is the charter state key of a CTO conversation. It cannot be a
// gateway session ID.
const ctoTurnKeyPrefix = "claude-cto\x00"

func ctoTurnKey(native string) string { return ctoTurnKeyPrefix + native }

// seed records a block as already sent, for a conversation that got it in its
// launch system prompt. It is false when the conversation has state already
// or has compacted since the daemon started: then the block is due as usual.
func (c *charterSendState) seed(sid, charter, notes string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, have := c.sent[sid]; have {
		return false
	}
	sent := charterSent{charter: charterHash(charter)}
	if notes != "" {
		sent.notes = charterHash(notes)
	}
	if c.sent == nil {
		c.sent = map[string]charterSent{}
	}
	c.sent[sid] = sent
	return true
}

// ctoBlockForTurn is the start block text the Claude CTO's prompt hook prints
// this turn, or "" when its conversation has the current one. The block is the
// CTO's charter, read through context.get, then the note titles, the standing
// orders and the handover pointer. The first prompt the daemon sees of a
// conversation only records the block: the launch put it in the system prompt.
// A read that fails sends nothing and changes no state, so a gateway that is
// down never looks like removed charter, notes or orders.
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
	brief, err := d.standingOrdersBrief(ctx)
	if err != nil {
		return ""
	}
	// An empty list is a change the CTO must hear about: removing the last
	// order would otherwise leave the old orders standing in its context.
	orders := joinCharter(brief, d.ctoHandoverPointer())
	if orders == "" {
		orders = ctoNoStandingOrders
	}
	// The notes slot below carries the notes, the orders and the pointer, in
	// the order the start block has them.
	tail := joinCharter(got.Notes, orders)
	key := ctoTurnKey(native)
	if d.charterSends.seed(key, got.Charter, tail) {
		return ""
	}
	return joinCharter(d.charterBlockForTurn(key, got.Charter), d.notesBlockForTurn(key, tail))
}

// notesBlockForTurn is the notes line the Claude Code hook prints this turn:
// on the first prompt, after a compaction and when the line changed. It is one
// short line, so a change sends it whole. For the CTO the slot also holds the
// standing orders and the handover pointer after the notes, so a change to
// either sends the whole tail again.
func (d *Daemon) notesBlockForTurn(sid, index string) string {
	if index == "" {
		return ""
	}
	c := &d.charterSends
	hash := charterHash(index)
	c.mu.Lock()
	prev, have := c.sent[sid]
	if have && prev.notes == hash {
		c.mu.Unlock()
		return ""
	}
	prev.notes = hash
	if c.sent == nil {
		c.sent = map[string]charterSent{}
	}
	c.sent[sid] = prev
	c.mu.Unlock()
	c.save(sid, prev)
	return index
}
