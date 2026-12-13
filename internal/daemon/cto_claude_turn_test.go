package daemon

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The Claude CTO is kept out of d.sessions, so its prompt hook has a path of
// its own in policyCall. These tests run that hook on a daemon that is never
// started, with a fake gateway, so they need no socket.

const ctoHookNative = "cto-native"

type ctoHookRig struct {
	t   *testing.T
	d   *Daemon
	dir string // the transcripts

	mu      sync.Mutex
	charter string
	notes   string
}

func newCTOHookRig(t *testing.T) *ctoHookRig {
	t.Helper()
	state := t.TempDir()
	r := &ctoHookRig{t: t, dir: t.TempDir()}
	d, err := New(Config{StateDir: state, SocketPath: filepath.Join(state, "unused.sock"), testGatewayCall: r.gateway})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)
	t.Cleanup(d.claudeChecks.Wait)
	if _, err := d.st.db.Exec(`INSERT INTO cto_network(id,session_id) VALUES(1,'s_cto')`); err != nil {
		t.Fatal(err)
	}
	d.claudeCTO.setSession(ctoHookNative)
	d.claudeOwnerWait = 100 * time.Millisecond
	r.d = d
	return r
}

// gateway answers the reads the CTO's start block is made of: its charter, the
// notes index.
func (r *ctoHookRig) gateway(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch typ {
	case "context.get":
		raw, err := json.Marshal(protocol.PolicyGot{Charter: r.charter, Notes: r.notes})
		return raw, true, err
	case "standing.list":
		// The block no longer holds orders, so a turn must not read them.
		r.t.Errorf("the CTO's turn read the standing orders")
	}
	return nil, false, nil
}

func (r *ctoHookRig) setCharter(text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.charter = text
}

func (r *ctoHookRig) setNotes(index string) {
	r.mu.Lock()
	r.notes = index
	r.mu.Unlock()
}

// hook runs the Claude Code hook of a session as the command line sends it.
func (r *ctoHookRig) hook(native string, p protocol.PolicyRequest) protocol.PolicyResult {
	r.t.Helper()
	p.Harness, p.NativeID = "claude", native
	raw, _ := json.Marshal(p)
	res, err := (&localConn{d: r.d, client: "cli"}).policyCall(context.Background(), "cli", nil, raw)
	if err != nil {
		r.t.Fatal(err)
	}
	return res.(protocol.PolicyResult)
}

func (r *ctoHookRig) prompt(text string) string {
	return r.hook(ctoHookNative, protocol.PolicyRequest{Prompt: text}).Charter
}

func (r *ctoHookRig) compacted(native string) {
	r.t.Helper()
	raw, _ := json.Marshal(protocol.CompactionRequest{Harness: "claude", NativeID: native})
	if _, err := (&localConn{d: r.d, client: "cli"}).compactionCall("cli", raw); err != nil {
		r.t.Fatal(err)
	}
}

// The launch system prompt holds the start block, and a compaction keeps that
// old text. The hook leaves the block out until the charter changes or the
// conversation compacts, and then sends the current block once.
func TestClaudeCTOHookSendsCurrentCharterAfterChangeAndCompaction(t *testing.T) {
	r := newCTOHookRig(t)
	r.setCharter("bug reports from the owner's agents")
	if got := r.prompt("hello"); got != "" {
		t.Fatalf("the launch block was repeated on the first prompt: %q", got)
	}
	r.setCharter("bug reports and feature requests")
	got := r.prompt("next")
	if !strings.Contains(got, protocol.CharterChangedNotice) || !strings.Contains(got, "bug reports and feature requests") || strings.Contains(got, "bug reports from the owner's agents") {
		t.Fatalf("a changed charter was not sent as the current block: %q", got)
	}
	if got := r.prompt("again"); got != "" {
		t.Fatalf("an unchanged block was sent again: %q", got)
	}
	// Another conversation's compaction is not the CTO's.
	r.compacted("someone-else")
	if got := r.prompt("still"); got != "" {
		t.Fatalf("another session's compaction resent the CTO block: %q", got)
	}
	r.setCharter("keep workers small")
	r.setNotes("Notes of your agent:\n- garden-plan (fact): where the garden repo goes")
	r.compacted(ctoHookNative)
	got = r.prompt("after compaction")
	if !strings.Contains(got, "keep workers small") || !strings.Contains(got, "garden-plan") || strings.Contains(got, "bug reports and feature requests") {
		t.Fatalf("the first prompt after a compaction did not carry the current block: %q", got)
	}
	if got := r.prompt("later"); got != "" {
		t.Fatalf("the block was sent twice after one compaction: %q", got)
	}
}

// A gateway that cannot answer must not look like a charter that was removed.
func TestClaudeCTOHookSendsNothingWhenCharterCannotBeRead(t *testing.T) {
	r := newCTOHookRig(t)
	r.setCharter("bug reports from the owner's agents")
	r.prompt("hello")
	r.d.cfg.testGatewayCall = func(context.Context, string, any) (json.RawMessage, bool, error) {
		return nil, true, errNotConnected
	}
	if got := r.prompt("gateway down"); got != "" {
		t.Fatalf("a failed read sent a block: %q", got)
	}
}
