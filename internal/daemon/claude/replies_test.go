package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/daemon"
	"github.com/niparis/agent-net/internal/protocol"
)

// memBook is an in-memory daemon.ReplyBook. The daemon's own tests check the
// daemon.db version; this one lets a test give one book to two adapters, as a
// restarted daemon gets the same daemon.db.
type memBook struct {
	mu     sync.Mutex
	rows   []daemon.ClaudeDelivery
	closed map[string]string
}

func (b *memBook) SaveDelivery(r daemon.ClaudeDelivery) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, x := range b.rows {
		if x.MessageID == r.MessageID {
			return nil
		}
	}
	if r.DeliveredAt.IsZero() {
		r.DeliveredAt = time.Now()
	}
	if r.ExpiresAt.IsZero() {
		r.ExpiresAt = r.DeliveredAt.Add(protocol.DefaultTTL)
	}
	b.rows = append(b.rows, r)
	return nil
}

func (b *memBook) SaveFrame(f daemon.ClaudeDelivery) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, x := range b.rows {
		if x.MessageID == f.MessageID {
			b.rows[i].Frame, b.rows[i].ReplySock, b.rows[i].Preview = f.Frame, f.ReplySock, f.Preview
			b.rows[i].FrameLines, b.rows[i].FrameChars, b.rows[i].FrameChars16 = f.FrameLines, f.FrameChars, f.FrameChars16
			b.rows[i].FrameHash = f.FrameHash
			return nil
		}
	}
	if f.DeliveredAt.IsZero() {
		f.DeliveredAt = time.Now()
	}
	if f.ExpiresAt.IsZero() {
		f.ExpiresAt = f.DeliveredAt.Add(protocol.DefaultTTL)
	}
	b.rows = append(b.rows, f)
	return nil
}

func (b *memBook) ForgetDelivery(id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	kept := b.rows[:0]
	for _, x := range b.rows {
		if x.MessageID != id {
			kept = append(kept, x)
		}
	}
	b.rows = kept
	return nil
}

func (b *memBook) OpenRequests(recipient, sender, conv string, now time.Time) ([]daemon.ClaudeDelivery, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []daemon.ClaudeDelivery
	for _, x := range b.rows {
		if x.Recipient == recipient && x.Sender == sender && (conv == "" || x.ConversationID == conv) &&
			x.Type == protocol.TypeRequest && b.closed[x.MessageID] == "" && x.ExpiresAt.After(now) {
			out = append(out, x)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].DeliveredAt.After(out[j].DeliveredAt) })
	return out, nil
}

func (b *memBook) CloseRequests(ids []string, match string, at time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed == nil {
		b.closed = map[string]string{}
	}
	for _, id := range ids {
		b.closed[id] = match
	}
	return nil
}

func (b *memBook) ReplyAddresses() ([]daemon.ReplyAddress, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	seen := map[daemon.ReplyAddress]bool{}
	var out []daemon.ReplyAddress
	for _, x := range b.rows {
		a := daemon.ReplyAddress{Sender: x.Sender, ConversationID: x.ConversationID}
		if x.Type != protocol.TypeRequest || (x.ReplySock != "" && filepath.Base(x.ReplySock) == x.Sender+".sock") {
			a.ConversationID = ""
		}
		if (x.Type == protocol.TypeRequest || x.Sender != "agent-net") && x.ExpiresAt.After(time.Now()) && !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	return out, nil
}

func (b *memBook) closedAs(id string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed[id]
}

func request(id, from, conv string) protocol.Message {
	return protocol.Message{ID: id, From: from, To: "s_claude", ConversationID: conv, Type: protocol.TypeRequest,
		Body: "please " + id, FromName: from, FromHarness: "pi"}
}

// deliver sends m to the rig's Claude session and returns the reply address
// its frame names.
func (r *rig) deliver(m protocol.Message) string {
	r.t.Helper()
	res := r.a.Deliver(context.Background(), protocol.SessionInfo{NativeID: "sess-1", SessionID: "s_claude"}, m)
	if !res.Delivered {
		r.t.Fatalf("deliver %s: %+v", m.ID, res)
	}
	var f frame
	select {
	case line := <-r.lines:
		if err := json.Unmarshal([]byte(line), &f); err != nil {
			r.t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		r.t.Fatal("no frame in the inbox")
	}
	if !strings.HasPrefix(f.From, "uds:") {
		r.t.Fatalf("frame has no reply address: %q", f.From)
	}
	return strings.TrimPrefix(f.From, "uds:")
}

// answer writes Claude's SendMessage frame to a reply address and returns
// what the adapter forwarded.
func (r *rig) answer(addr, body string) protocol.MsgSend {
	r.t.Helper()
	line, _ := json.Marshal(map[string]any{"type": "user", "msgV": 1, "msg_id": "uuid-" + body, "from": "uds:" + r.inboxPath,
		"message": map[string]any{"role": "user", "content": body}})
	c, err := net.Dial("unix", addr)
	if err != nil {
		r.t.Fatal(err)
	}
	c.Write(append(line, '\n'))
	c.Close()
	select {
	case p := <-r.host.sent:
		return p
	case <-time.After(5 * time.Second):
		r.t.Fatal("reply was not forwarded")
	}
	return protocol.MsgSend{}
}

func newBookRig(t *testing.T) *rig {
	r := newRig(t)
	eventually(t, "session found", func() bool { return len(r.host.current()) == 1 })
	return r
}

// Two open requests from two senders: each answer goes to its own sender's
// request.
func TestClaudeRepliesTwoSendersDoNotCross(t *testing.T) {
	r := newBookRig(t)
	bob := r.deliver(request("m_bob", "s_bob", "c_bob"))
	carol := r.deliver(request("m_carol", "s_carol", "c_carol"))
	if bob == carol {
		t.Fatal("two senders share a reply address")
	}
	if p := r.answer(carol, "to carol"); p.Recipient != "s_carol" || p.ParentID != "m_carol" || p.Type != protocol.TypeReply {
		t.Fatalf("carol's answer = %+v", p)
	}
	if p := r.answer(bob, "to bob"); p.Recipient != "s_bob" || p.ParentID != "m_bob" || p.Type != protocol.TypeReply {
		t.Fatalf("bob's answer = %+v", p)
	}
}

// Two open requests from one sender in two conversations: each conversation
// has its own reply address, so the answers do not cross. The in-memory map
// used to send both to the last message delivered.
func TestClaudeRepliesSameSenderTwoConversationsDoNotCross(t *testing.T) {
	r := newBookRig(t)
	first := r.deliver(request("m_first", "s_bob", "c_first"))
	second := r.deliver(request("m_second", "s_bob", "c_second"))
	if first == second {
		t.Fatal("two conversations share a reply address")
	}
	if p := r.answer(first, "first answer"); p.ParentID != "m_first" {
		t.Fatalf("answer to the first conversation = %+v, want parent m_first", p)
	}
	if p := r.answer(second, "second answer"); p.ParentID != "m_second" {
		t.Fatalf("answer to the second conversation = %+v, want parent m_second", p)
	}
	eventually(t, "m_first closed", func() bool { return r.book.closedAs("m_first") == daemon.ReplyMatchExact })
	eventually(t, "m_second closed", func() bool { return r.book.closedAs("m_second") == daemon.ReplyMatchExact })
	// The sweep only closes sockets whose rows have left daemon.db. The
	// answered request row is still live, so its socket stays and a further
	// message in the conversation has no request to answer, and stays in the
	// conversation.
	r.a.sweepReplies()
	if p := r.answer(second, "one more thing"); p.ParentID != "" || p.ConversationID != "c_second" || p.Type != protocol.TypeReply {
		t.Fatalf("follow-up = %+v, want the conversation c_second with no parent", p)
	}
}

// Two open requests from one sender in one conversation and no clear signal:
// the answer goes to the conversation, not to a guessed message, and the
// record says so. A body that names exactly one of them is a clear signal.
func TestClaudeRepliesUnsureMatchThreadsToConversation(t *testing.T) {
	r := newBookRig(t)
	addr := r.deliver(request("m_one", "s_bob", "c_1"))
	if again := r.deliver(request("m_two", "s_bob", "c_1")); again != addr {
		t.Fatalf("one conversation has two reply addresses: %s and %s", addr, again)
	}
	p := r.answer(addr, "done")
	if p.ParentID != "" || p.ConversationID != "c_1" || p.Type != protocol.TypeReply || p.Recipient != "s_bob" {
		t.Fatalf("unsure answer = %+v, want a reply in c_1 with no parent", p)
	}
	for _, id := range []string{"m_one", "m_two"} {
		eventually(t, id+" closed as conversation", func() bool { return r.book.closedAs(id) == daemon.ReplyMatchConversation })
	}
	r.host.mu.Lock()
	logs := strings.Join(r.host.logs, "\n")
	r.host.mu.Unlock()
	if !strings.Contains(logs, "threaded to conversation c_1") {
		t.Fatalf("the unsure match is not logged:\n%s", logs)
	}

	r.deliver(request("m_three", "s_bob", "c_1"))
	r.deliver(request("m_four", "s_bob", "c_1"))
	if p := r.answer(addr, "about m_three: done"); p.ParentID != "m_three" {
		t.Fatalf("answer naming m_three = %+v", p)
	}
	// m_three's close comes from the same call as the answer's close, so once
	// it has landed, m_four's state is final.
	eventually(t, "m_three closed as exact", func() bool { return r.book.closedAs("m_three") == daemon.ReplyMatchExact })
	if got := r.book.closedAs("m_four"); got != "" {
		t.Fatalf("m_four closed as %q by an answer to m_three", got)
	}
}

// A restarted daemon has the same daemon.db: the new adapter listens on the
// reply addresses again and matches the answer to the request delivered
// before the restart.
func TestClaudeRepliesSurviveRestart(t *testing.T) {
	r := newBookRig(t)
	addr := r.deliver(request("m_before", "s_bob", "c_1"))
	r.stop()
	eventually(t, "old reply socket closed", func() bool { _, err := os.Stat(addr); return os.IsNotExist(err) })

	r.a = New(r.a.cfg)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := r.a.Start(ctx, r.host); err != nil {
		t.Fatal(err)
	}
	eventually(t, "session found again", func() bool { return len(r.host.current()) == 1 })
	if p := r.answer(addr, "after restart"); p.ParentID != "m_before" || p.Recipient != "s_bob" {
		t.Fatalf("answer after restart = %+v, want parent m_before", p)
	}
}

// An inbox that refuses the connection never saw the message: its row goes.
func TestClaudeRepliesForgetUndeliveredRequest(t *testing.T) {
	r := newBookRig(t)
	r.inbox.Close()
	res := r.a.Deliver(context.Background(), protocol.SessionInfo{NativeID: "sess-1", SessionID: "s_claude"}, request("m_lost", "s_bob", "c_1"))
	if res.Delivered {
		t.Fatal("delivered to a closed inbox")
	}
	if open, _ := r.book.OpenRequests("s_claude", "s_bob", "", time.Now()); len(open) != 0 {
		t.Fatalf("an undelivered request is open: %+v", open)
	}
}

// When housekeeping prunes the rows of a conversation, its reply socket is
// closed at the next sweep.
func TestClaudeRepliesSweepClosesPrunedAddresses(t *testing.T) {
	r := newBookRig(t)
	addr := r.deliver(request("m_gone", "s_bob", "c_gone"))
	keep := r.deliver(request("m_kept", "s_bob", "c_kept"))
	r.book.ForgetDelivery("m_gone")
	r.a.sweepReplies()
	if _, err := os.Stat(addr); !os.IsNotExist(err) {
		t.Fatalf("reply socket of a pruned conversation is still there: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("reply socket of a kept conversation went: %v", err)
	}
	if legacy := filepath.Join(r.a.cfg.ReplyDir, "s_bob.sock"); exists(legacy) {
		t.Fatal("unused sender socket remains")
	}
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestClaudeReopenOneListener(t *testing.T) {
	r := newBookRig(t)
	r.book.SaveDelivery(daemon.ClaudeDelivery{MessageID: "m", Sender: "s_bob", ConversationID: "c_one", Type: protocol.TypeRequest})
	r.a.reopenReplies()
	r.a.mu.Lock()
	n := len(r.a.replies)
	r.a.mu.Unlock()
	if n != 1 {
		t.Fatalf("listeners=%d want 1", n)
	}
}
func TestClaudeSweepClosesSender(t *testing.T) {
	r := newBookRig(t)
	addr, err := r.a.replySocket("s_bob", "")
	if err != nil {
		t.Fatal(err)
	}
	r.a.mu.Lock()
	ln := r.a.replies[replyKey{"s_bob", ""}]
	r.a.mu.Unlock()
	eventually(t, "listener accepting", func() bool { return replyAcceptGoroutines() > 0 })
	r.a.sweepReplies()
	eventually(t, "reply Accept goroutine ended", func() bool { return replyAcceptGoroutines() == 0 })
	ln.(*net.UnixListener).SetDeadline(time.Now())
	if _, err := ln.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatal("listener still accepts")
	}
	if exists(addr) {
		t.Fatal("sender socket remains")
	}
}
func TestClaudeSenderReplySurvivesRestart(t *testing.T) {
	r := newBookRig(t)
	addr := r.deliver(request("m_plain", "s_bob", ""))
	r.a.closeReplies()
	r.a.reopenReplies()
	if p := r.answer(addr, "plain answer"); p.ParentID != "m_plain" {
		t.Fatalf("answer=%+v", p)
	}
}

func replyAcceptGoroutines() int {
	buf := make([]byte, 1<<20)
	return strings.Count(string(buf[:runtime.Stack(buf, true)]), "claude.(*Adapter).listenReply.func1")
}

func TestClaudeLegacySenderReplySurvivesRestart(t *testing.T) {
	r := newBookRig(t)
	r.deliver(request("m_legacy", "s_bob", "c_old"))
	addr := filepath.Join(r.a.cfg.ReplyDir, "s_bob.sock")
	r.book.mu.Lock()
	r.book.rows[0].ReplySock = addr
	r.book.mu.Unlock()
	r.a.closeReplies()
	r.a.reopenReplies()
	r.a.sweepReplies()
	if p := r.answer(addr, "old frame answer"); p.ParentID != "m_legacy" {
		t.Fatalf("answer=%+v", p)
	}
}

type persistentReplyHost struct {
	*fakeHost
	book daemon.ReplyBook
}

func (h persistentReplyHost) Replies() daemon.ReplyBook { return h.book }

func TestClaudeGeneratedReplyListeners(t *testing.T) {
	r := newBookRig(t)
	root := t.TempDir()
	for _, key := range []string{"HOME", "AGENT_NET_CONFIG_DIR", "AGENT_NET_STATE_DIR", "AGENT_NET_SOCKET", "AGENT_NET_GATEWAY_DATA", "AGENT_NET_CLAUDE_SESSIONS_DIR"} {
		t.Setenv(key, filepath.Join(root, key))
	}
	d, err := daemon.New(daemon.Config{HomeDir: root, StateDir: filepath.Join(root, "state"), SocketPath: filepath.Join(root, "daemon.sock"), ClaudeSessionsDir: r.sessions, PiSessionsDir: filepath.Join(root, "pi")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Stop)
	book := d.Replies()
	a := New(r.a.cfg)
	a.host = persistentReplyHost{r.host, book}
	a.ctx = context.Background()
	t.Cleanup(a.closeReplies)
	for i := 0; i < 300; i++ {
		typ := protocol.TypeNotification
		if i < 5 || i == 299 {
			typ = protocol.TypeRequest
		} else if i < 100 {
			typ = protocol.TypeReply
		} else if i < 160 {
			typ = "batch"
		}
		expiry := time.Now().Add(-time.Hour)
		if i < 280 {
			expiry = time.Now().Add(time.Hour)
		}
		sender := "agent-net"
		if typ == protocol.TypeRequest {
			sender = fmt.Sprintf("s_%d", i)
		} else if i < 100 {
			sender = fmt.Sprintf("s_peer%d", i%7)
		}
		if err := book.SaveDelivery(daemon.ClaudeDelivery{MessageID: fmt.Sprintf("m_%d", i), Sender: sender, ConversationID: "c", Type: typ, ExpiresAt: expiry}); err != nil {
			t.Fatal(err)
		}
		// Reproduce the old restart path: retained rows opened both sockets.
		for _, conv := range []string{"", "c"} {
			if _, err := a.listenReply(replyKey{sender, conv}); err != nil {
				t.Fatal(err)
			}
		}
	}
	a.mu.Lock()
	before := len(a.replies)
	a.mu.Unlock()
	a.sweepReplies()
	a.mu.Lock()
	swept := len(a.replies)
	a.mu.Unlock()
	if swept != 12 {
		t.Fatalf("swept listeners=%d want 12", swept)
	}
	a.closeReplies()
	a.reopenReplies()
	a.mu.Lock()
	n := len(a.replies)
	a.mu.Unlock()
	t.Logf("generated daemon.db: 300 rows, 280 unexpired, 5 open requests + 7 distinct peer senders: listeners before=%d after=%d", before, n)
	if n != 12 {
		t.Fatalf("listeners=%d want 12", n)
	}
	if err := book.CloseRequests([]string{"m_0"}, daemon.ReplyMatchExact, time.Now()); err != nil {
		t.Fatal(err)
	}
	a.sweepReplies()
	if !exists(a.replyPath(replyKey{"s_0", "c"})) {
		t.Fatal("answered request socket closed while its row is live")
	}
	if err := book.ForgetDelivery("m_0"); err != nil {
		t.Fatal(err)
	}
	a.sweepReplies()
	if exists(a.replyPath(replyKey{"s_0", "c"})) {
		t.Fatal("socket of a removed row remains")
	}
	if exists(a.replyPath(replyKey{"s_299", "c"})) {
		t.Fatal("expired request socket remains")
	}
}

func TestClaudePeerNonRequestsShareReplySocket(t *testing.T) {
	r := newBookRig(t)
	var addr string
	for i, typ := range []string{protocol.TypeNotification, protocol.TypeReply, "batch"} {
		m := request(fmt.Sprintf("m_%d", i), "s_bob", fmt.Sprintf("c_%d", i))
		m.Type = typ
		got := r.deliver(m)
		t.Logf("step deliver %s: from=uds:<reply-dir>/%s", typ, filepath.Base(got))
		if filepath.Base(got) != "s_bob.sock" {
			t.Fatalf("address=%s want shared sender socket", got)
		}
		if addr != "" && got != addr {
			t.Fatal("sender has multiple addresses")
		}
		addr = got
	}
	r.a.sweepReplies()
	if p := r.answer(addr, "follow up"); p.Recipient != "s_bob" {
		t.Fatalf("reply=%+v", p)
	} else {
		t.Logf("step answer: recipient=%s type=%s", p.Recipient, p.Type)
	}
	r.a.closeReplies()
	r.a.reopenReplies()
	if p := r.answer(addr, "after restart"); p.Recipient != "s_bob" {
		t.Fatalf("reply=%+v", p)
	} else {
		t.Logf("step answer: recipient=%s type=%s", p.Recipient, p.Type)
	}
	r.book.mu.Lock()
	r.book.rows = nil
	r.book.mu.Unlock()
	r.a.sweepReplies()
	if exists(addr) {
		t.Fatal("pruned sender socket remains")
	}
}

func TestClaudeSystemFramesHaveNoReplyAddress(t *testing.T) {
	r := newBookRig(t)
	for i, typ := range []string{protocol.TypeNotification, protocol.TypeReply, "batch"} {
		m := request(fmt.Sprintf("system_%d", i), "agent-net", "c_system")
		m.Type, m.FromHarness = typ, "agent-net"
		res := r.a.Deliver(context.Background(), protocol.SessionInfo{NativeID: "sess-1", SessionID: "s_claude"}, m)
		if !res.Delivered {
			t.Fatalf("deliver: %+v", res)
		}
		var f frame
		if err := json.Unmarshal([]byte(<-r.lines), &f); err != nil {
			t.Fatal(err)
		}
		t.Logf("step deliver %s: from=%q content=%s", typ, f.From, f.Message.Content)
		if f.From != "" {
			t.Fatalf("system frame from=%q", f.From)
		}
	}
	r.a.reopenReplies()
	r.a.sweepReplies()
	r.a.mu.Lock()
	n := len(r.a.replies)
	r.a.mu.Unlock()
	if n != 0 {
		t.Fatalf("system listeners=%d", n)
	}
	m := request("system_request", "agent-net", "c_request")
	m.Batch = []protocol.Message{m}
	m.Type = "batch"
	if addr := r.deliver(m); !exists(addr) {
		t.Fatal("system request has no listener")
	}
}

func TestClaudeAnsweredRequestSocketStaysUntilRowLeaves(t *testing.T) {
	r := newBookRig(t)
	addr := r.deliver(request("m_answer", "s_bob", "c_answer"))
	r.answer(addr, "done")
	eventually(t, "request marked answered", func() bool { return r.book.closedAs("m_answer") != "" })
	r.a.sweepReplies()
	if _, err := os.Stat(addr); err != nil {
		t.Fatalf("answered request socket went while its row is live: %v", err)
	}
	if p := r.answer(addr, "one more thing"); p.ParentID != "" || p.ConversationID != "c_answer" {
		t.Fatalf("follow-up = %+v, want a reply in c_answer with no parent", p)
	}
	r.book.ForgetDelivery("m_answer")
	r.a.sweepReplies()
	if _, err := os.Stat(addr); !os.IsNotExist(err) {
		t.Fatalf("socket of a conversation with no row left still exists: %v", err)
	}
}
