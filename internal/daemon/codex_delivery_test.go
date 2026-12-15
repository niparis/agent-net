package daemon

import (
	"context"
	"fmt"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// codexConfirmNode is a node with a Codex app server (the fake), with the
// delivery check on or off (decision 0171, part b).
func codexConfirmNode(t *testing.T, g *testGateway, f *fakeShared, confirm bool) (*node, *logBuf) {
	t.Helper()
	logs := &logBuf{}
	n := startNode(t, g, nodeOpts{cmdline: "pi", logger: log.New(logs, "", 0), cfg: func(c *Config) {
		c.CodexHome = f.home
		c.CodexInterval = time.Second
		c.testNoDeliveryConfirm = !confirm
		c.deliveryConfirmWait = scaled(500 * time.Millisecond)
	}})
	eventually(t, "the thread is a session", func() bool { return n.d.SessionID("codex", "t-open") != "" })
	return n, logs
}

// codexDeliver delivers m to the open thread through the Codex adapter, as the
// daemon does for a session.
func codexDeliver(t *testing.T, n *node, m protocol.Message) {
	t.Helper()
	codexDeliverTo(t, n, "t-open", "api", m)
}

// codexDeliverTo is codexDeliver for another thread and its repo's project.
func codexDeliverTo(t *testing.T, n *node, native, project string, m protocol.Message) {
	t.Helper()
	a := n.d.adapters["codex"].(*codexAdapter)
	// The daemon fills the repo of a session from its folder, and the start block
	// is the charter of that repo's project.
	info := protocol.SessionInfo{Harness: "codex", NativeID: native, SessionID: n.d.SessionID("codex", native), Repo: protocol.RepoInfo{Project: project}}
	if res := a.Deliver(context.Background(), info, m); !res.Delivered {
		t.Fatalf("delivery refused: %s", res.Detail)
	}
}

// queuedCopies counts the queue calls for one message ID.
func queuedCopies(f *fakeShared, msgID string) int {
	n := 0
	for _, q := range f.queue() {
		if q.ClientID == msgID {
			n++
		}
	}
	return n
}

// queuedText is the text of the newest queue call for one message ID.
func queuedText(f *fakeShared, msgID string) string {
	text := ""
	for _, q := range f.queue() {
		if q.ClientID == msgID {
			text = q.Text
		}
	}
	return text
}

// turnTexts is the prompt of each turn/start the fake got, in order.
func (f *fakeShared) turnTexts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.turns...)
}

// A queued message whose turn Codex starts is confirmed from the notice, with
// no read of the thread, and is queued once. Codex starts the turn of an idle
// thread at once, so the notice can reach the daemon before the queue call
// returns. The fake sends it there: the test has no timing of its own, and the
// check has the notice in hand when its timer fires. Both the confirm log and
// the calls are read once, after the check has ended.
func TestCodexQueuedMessageTakenIsNotSentAgain(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	f.set(fakeThread{ID: "t-open", Cwd: "/work/api", Status: "idle", Source: "cli"})
	f.mu.Lock()
	f.noticeBeforeReply = true
	f.mu.Unlock()
	n, logs := codexConfirmNode(t, g, f, true)
	m := protocol.Message{ID: "msg-codex-taken", Body: "check the build", From: "agent-a", FromName: "agent-a"}
	codexDeliver(t, n, m)
	eventually(t, "the delivery confirmed", func() bool { return len(logs.lines("session.delivery_confirmed msg="+m.ID)) == 1 })
	if got := queuedCopies(f, m.ID); got != 1 {
		t.Fatalf("queue calls for a taken message: %d, want 1", got)
	}
	if lines := logs.lines("session.delivery_retry", "session.restart_for_delivery"); len(lines) != 0 {
		t.Fatalf("a taken message was sent again: %v", lines)
	}
}

// The app server can miss a notice even though the item is in the thread.
func TestCodexRecoveryFindsTakenItem(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	f.set(fakeThread{ID: "t-open", Cwd: "/work/api", Status: "idle", Source: "cli"})
	n, logs := codexConfirmNode(t, g, f, true)
	m := protocol.Message{ID: "msg-taken", Body: "check", From: "agent-a"}
	f.mu.Lock()
	f.items = map[string][]any{"t-open": {map[string]any{"type": "userMessage", "clientId": m.ID}}}
	f.mu.Unlock()
	codexDeliver(t, n, m)
	eventually(t, "item confirmed", func() bool { return len(logs.lines("session.delivery_confirmed msg="+m.ID)) == 1 })
	if got := queuedCopies(f, m.ID); got != 1 || len(f.turnTexts()) != 0 {
		t.Fatalf("taken message queued %d times, turns %q", got, f.turnTexts())
	}
}

// A waiting message starts from the queue only after the thread becomes idle.
func TestCodexRecoveryStartsQueuedMessageWhenIdle(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	f.set(fakeThread{ID: "t-open", Cwd: "/work/api", Status: "active", Source: "cli"})
	f.items = map[string][]any{"t-open": {}}
	n, _ := codexConfirmNode(t, g, f, true)
	m := protocol.Message{ID: "msg-queued", Body: "check", From: "agent-a"}
	codexDeliver(t, n, m)
	eventually(t, "busy queue checked", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.queueReads > 0 })
	if got := queuedCopies(f, m.ID); got != 1 || len(f.turnTexts()) != 0 {
		t.Fatalf("busy message queued %d times, turns %q", got, f.turnTexts())
	}
	f.set(fakeThread{ID: "t-open", Cwd: "/work/api", Status: "idle", Source: "cli"})
	eventually(t, "queued turn started", func() bool { return len(f.turnTexts()) == 1 })
	if got := queuedCopies(f, m.ID); got != 1 {
		t.Fatalf("queue calls: %d", got)
	}
}

// A message absent from both the queue and the thread is sent once more.
func TestCodexRecoveryResendsMissingMessage(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	f.set(fakeThread{ID: "t-open", Cwd: "/work/api", Status: "idle", Source: "cli"})
	f.items = map[string][]any{"t-open": {}}
	n, _ := codexConfirmNode(t, g, f, true)
	m := protocol.Message{ID: "msg-missing", Body: "check", From: "agent-a"}
	codexDeliver(t, n, m)
	f.mu.Lock()
	f.waiting = nil
	f.mu.Unlock()
	eventually(t, "missing message resent", func() bool { return queuedCopies(f, m.ID) == 2 })
}

// After a compaction the next message to a Codex session carries the session's
// start block again, once. Codex has no hook for it, so the daemon sends it.
func TestCodexSessionStartBlockAgainAfterCompaction(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	f.set(fakeThread{ID: "t-open", Cwd: "/work/api", Status: "idle", Source: "cli"})
	n, _ := codexConfirmNode(t, g, f, false)
	// The charter of the session's node is its start block.
	cliClient(t, n).mustCall("charter_set", map[string]any{"node": "api", "attr": "purpose", "value": "The API service that the owner runs"})
	ctx := context.Background()
	sid := n.d.SessionID("codex", "t-open")
	block := n.d.codexStartBlock(ctx, sid, "api", "")
	if block == "" {
		t.Fatal("the session has no start block to send")
	}
	got, ok := n.d.policyOf(ctx, sid)
	if !ok {
		t.Fatal("cannot read initial charter")
	}
	n.d.charterSends.record(n.d.charterSends.planSend(sid, got.Charter, got.Notes))()
	first := protocol.Message{ID: "msg-codex-c1", Body: "first", From: "agent-a", FromName: "agent-a"}
	codexDeliver(t, n, first)
	if got := queuedText(f, first.ID); got != codexFrame(first) {
		t.Fatalf("a message before any compaction carries the block: %q", got)
	}
	n.d.noteCompacted("codex", "t-open", time.Now().Unix(), "fill 80%")
	second := protocol.Message{ID: "msg-codex-c2", Body: "second", From: "agent-a", FromName: "agent-a"}
	codexDeliver(t, n, second)
	if got := queuedText(f, second.ID); !strings.HasPrefix(got, block) || !strings.HasSuffix(got, codexFrame(second)) {
		t.Fatalf("the first message after a compaction lacks the start block: %q", got)
	}
	third := protocol.Message{ID: "msg-codex-c3", Body: "third", From: "agent-a", FromName: "agent-a"}
	codexDeliver(t, n, third)
	if got := queuedText(f, third.ID); got != codexFrame(third) {
		t.Fatalf("the start block was sent twice for one compaction: %q", got)
	}
}

// Five messages to a busy session leave one delivery check, the one for the
// newest message. The check ends when the session goes offline.
func TestCodexBusySessionKeepsOneCheck(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	f.set(fakeThread{ID: "t-open", Cwd: "/work/api", Status: "active", Source: "cli"})
	n, _ := codexConfirmNode(t, g, f, true)
	for i := 1; i <= 5; i++ {
		codexDeliver(t, n, protocol.Message{ID: fmt.Sprintf("msg-busy-%d", i), Body: "while busy", From: "agent-a", FromName: "agent-a"})
	}
	eventually(t, "one live check for the session", func() bool { return n.d.checkRuns.Load() == 1 })
	f.remove("t-open")
	f.notify("thread/closed")
	eventually(t, "the check ends when the session goes offline", func() bool { return n.d.checkRuns.Load() == 0 })
}

func codexCharterRig(t *testing.T) (*testGateway, *fakeShared, *node, string) {
	t.Helper()
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	f.set(fakeThread{ID: "t-open", Cwd: "/work/api", Status: "idle", Source: "cli"})
	n, _ := codexConfirmNode(t, g, f, false)
	sid := n.d.SessionID("codex", "t-open")
	n.d.mu.Lock()
	ls := n.d.sessions[key("codex", "t-open")]
	n.d.mu.Unlock()
	if text := n.d.charterTextFor(context.Background(), ls); text == "" {
		t.Fatal("cannot read initial charter")
	}
	return g, f, n, sid
}

func TestCodexChangedCharterDeliveredOnce(t *testing.T) {
	g, f, n, _ := codexCharterRig(t)
	if err := g.gw.Store().SetCharter("api", "purpose", "Build reliable services", "owner"); err != nil {
		t.Fatal(err)
	}
	n.d.charterEpoch.Add(1)
	first := protocol.Message{ID: "changed-one", Body: "first"}
	codexDeliver(t, n, first)
	if got := queuedText(f, first.ID); !strings.Contains(got, "Build reliable services") || !strings.Contains(got, protocol.CharterChangedNotice) {
		t.Fatalf("missing changed charter: %q", got)
	}
	t.Logf("step: change charter and deliver; frame: %s", queuedText(f, first.ID))
	second := protocol.Message{ID: "changed-two", Body: "second"}
	codexDeliver(t, n, second)
	if got := queuedText(f, second.ID); got != codexFrame(second) {
		t.Fatalf("charter repeated: %q", got)
	}
	t.Logf("step: deliver again; frame: %s", queuedText(f, second.ID))
}

func TestCodexNewMergerGetsBrief(t *testing.T) {
	g, f, n, sid := codexCharterRig(t)
	if err := g.gw.Store().SetMerger(protocol.MergerSetRequest{Project: "api", NodeID: n.d.cfg.NodeID, SessionID: sid}, "owner"); err != nil {
		t.Fatal(err)
	}
	n.d.charterEpoch.Add(1)
	m := protocol.Message{ID: "new-merger", Body: "merge"}
	codexDeliver(t, n, m)
	if got := queuedText(f, m.ID); !strings.Contains(got, protocol.MergerBrief) || !strings.Contains(got, protocol.CharterChangedNotice) {
		t.Fatalf("missing merger brief: %q", got)
	}
	t.Logf("step: assign merger and deliver; frame: %s", queuedText(f, m.ID))
}

func TestCodexUnchangedCharterAddsNothing(t *testing.T) {
	_, f, n, _ := codexCharterRig(t)
	m := protocol.Message{ID: "unchanged-charter", Body: "hello"}
	codexDeliver(t, n, m)
	if got := queuedText(f, m.ID); got != codexFrame(m) {
		t.Fatalf("unchanged charter added: %q", got)
	}
	t.Logf("step: deliver with unchanged charter; frame: %s", queuedText(f, m.ID))
}

func TestCodexCompactionNoticeRestoresCharter(t *testing.T) {
	_, f, n, _ := codexCharterRig(t)
	a := n.d.adapters["codex"].(*codexAdapter)
	a.onNote("item/completed", []byte(`{"threadId":"t-open","item":{"type":"contextCompaction"}}`))
	m := protocol.Message{ID: "compacted-notice", Body: "continue"}
	codexDeliver(t, n, m)
	if got := queuedText(f, m.ID); got == codexFrame(m) {
		t.Fatalf("compaction did not restore the start block: %q", got)
	}
	t.Logf("step: compact and deliver; frame: %s", queuedText(f, m.ID))
}

// A thread whose start instructions hold no charter gets it with its first
// delivered turn, and an edit after that with the next one.
func TestCodexCharterReachesFirstTurnAndLaterEdit(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	f.set(fakeThread{ID: "t-open", Cwd: "/work/api", Status: "idle", Source: "cli"})
	n, _ := codexConfirmNode(t, g, f, false)
	store := g.gw.Store()
	if err := store.SetCharter("api", "purpose", "Serve the API", "owner"); err != nil {
		t.Fatal(err)
	}
	n.d.charterEpoch.Add(1)
	first := protocol.Message{ID: "first-turn", Body: "hi"}
	codexDeliver(t, n, first)
	if got := queuedText(f, first.ID); !strings.Contains(got, "Serve the API") || strings.Contains(got, protocol.CharterChangedNotice) {
		t.Fatalf("first turn lacks the charter: %q", got)
	}
	if err := store.SetCharter("api", "rules", "Ship only on Mondays", "owner"); err != nil {
		t.Fatal(err)
	}
	n.d.charterEpoch.Add(1)
	next := protocol.Message{ID: "edit-turn", Body: "again"}
	codexDeliver(t, n, next)
	if got := queuedText(f, next.ID); !strings.Contains(got, "Ship only on Mondays") || !strings.Contains(got, protocol.CharterChangedNotice) {
		t.Fatalf("edit did not reach the next turn: %q", got)
	}
}
