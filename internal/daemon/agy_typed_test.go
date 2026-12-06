package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// typedDetail is what the sender sees while a typed message waits for the
// hook of the turn it started.
const typedDetail = "typed into herdr; waiting for the turn to start"

// typedOK says whether res is a message typed into an idle pane and waiting
// for the hook of the turn it started.
func typedOK(res Result) bool { return res.Queued && res.Detail == typedDetail }

// idleRig is an agy session in agent-net's herdr whose last hook was an idle
// Stop.
func idleRig(t *testing.T) *agyHerdrRig {
	t.Helper()
	r := startAgyInHerdr(t, true)
	r.hook(t, "SessionStart", false)
	r.hook(t, "Stop", true)
	r.settle(t)
	return r
}

// overdue moves the adapter's clock past the wait for a typed turn's hook and
// runs one discovery pass, which reads the pane.
func (r *agyHerdrRig) overdue() {
	a := r.adapter()
	a.skew.Add(int64(agyTurnConfirm + time.Second))
	a.refresh()
}

// An idle session gets its message typed into the pane. Typing is not the
// delivery: the message counts as delivered when the hook of the turn it
// started arrives, and that hook does not hand it to agy a second time.
func TestAgyTypedMessageConfirmedByNextHook(t *testing.T) {
	r := idleRig(t)
	if res := r.deliver("m_notice", "worker handed back"); !res.Queued || res.Detail != typedDetail {
		t.Fatalf("typed delivery: %+v", res)
	}
	if !strings.Contains(r.typed(), "\x1b[200~worker handed back") {
		t.Fatalf("not typed: %s", r.typed())
	}
	if r.n.d.st.isDelivered("m_notice") {
		t.Fatal("delivered before any turn started")
	}
	out, _ := json.Marshal(r.hook(t, "PreInvocation", false))
	if strings.Contains(string(out), "worker handed back") {
		t.Fatalf("the hook gave the typed message again: %s", out)
	}
	if !r.n.d.st.isDelivered("m_notice") {
		t.Fatal("the turn's hook did not confirm the typed message")
	}
}

// A typed message can start no turn: agy took the text but not the Enter, or
// got it while still finishing its turn. No hook comes, and before this fix
// the session looked busy until the owner typed. Once the hook is overdue the
// daemon reads the pane. An empty, idle prompt means the text was lost: the
// session is idle again and the message is typed again. A worker notice that
// came meanwhile goes with the hook of that turn.
func TestAgyLostTypedTurnIsTypedAgain(t *testing.T) {
	r := idleRig(t)
	if res := r.deliver("m_first", "first message"); !res.Queued || res.Detail != typedDetail {
		t.Fatalf("typed delivery: %+v", res)
	}
	if res := r.deliver("m_notice", "worker handed back"); !res.Queued {
		t.Fatalf("notice during the typed turn: %+v", res)
	}
	r.overdue()
	if n := strings.Count(r.typed(), "\x1b[200~first message"); n != 2 {
		t.Fatalf("typed %d times, want 2:\n%s", n, r.typed())
	}
	out, _ := json.Marshal(r.hook(t, "PreInvocation", false))
	if !strings.Contains(string(out), "worker handed back") || strings.Contains(string(out), "first message") {
		t.Fatalf("hook of the typed turn: %s", out)
	}
	if !r.n.d.st.isDelivered("m_first") || !r.n.d.st.isDelivered("m_notice") {
		t.Fatal("not both delivered after the turn's hook")
	}
}

// When the typed text still sits in agy's input box, only the Enter was lost.
// The daemon presses Enter again and does not type the text twice.
func TestAgyTypedTextLeftInBoxGetsEnterAgain(t *testing.T) {
	r := idleRig(t)
	r.deliver("m_first", "first message")
	r.setScreen(t, agyScreenPaste)
	r.overdue()
	if n := strings.Count(r.typed(), "send-keys w1:p1 enter"); n != 2 {
		t.Fatalf("Enter pressed %d times, want 2:\n%s", n, r.typed())
	}
	if n := strings.Count(r.typed(), "first message"); n != 1 {
		t.Fatalf("text typed %d times:\n%s", n, r.typed())
	}
}

// The gateway sends a typed but unconfirmed message again after a daemon
// restart. The new daemon knows it was typed, does not type it again, and the
// hook of its turn confirms it without handing it to agy a second time.
func TestAgyTypedMessageNotRetypedAfterRestart(t *testing.T) {
	r := idleRig(t)
	r.deliver("m_first", "first message")
	r.n.restart()
	r.settle(t)
	if res := r.deliver("m_first", "first message"); !res.Queued || res.Detail != typedDetail {
		t.Fatalf("the same message after the restart: %+v", res)
	}
	out, _ := json.Marshal(r.hook(t, "PreInvocation", false))
	if strings.Contains(string(out), "first message") {
		t.Fatalf("handed to agy again: %s", out)
	}
	if n := strings.Count(r.typed(), "first message"); n != 1 {
		t.Fatalf("typed %d times:\n%s", n, r.typed())
	}
	if !r.n.d.st.isDelivered("m_first") {
		t.Fatal("not confirmed by the turn's hook")
	}
}

// A typed turn that never started is still overdue after a daemon restart. A
// worker notice that reaches the new daemon is typed into the idle prompt.
func TestAgyLostTypedTurnAfterRestartWakesForNotice(t *testing.T) {
	r := idleRig(t)
	r.deliver("m_first", "first message")
	r.n.restart()
	r.settle(t)
	r.deliver("m_notice", "worker handed back")
	r.overdue()
	if !strings.Contains(r.typed(), "\x1b[200~worker handed back") {
		t.Fatalf("the notice was not typed:\n%s", r.typed())
	}
}

// hookConv sends one hook of conversation conv from the rig's agy process.
func (r *agyHerdrRig) hookConv(t *testing.T, conv, event string, idle bool) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"conversationId": conv, "event": event, "workspacePaths": []string{r.cwd}, "fullyIdle": idle})
	out, err := r.n.d.antigravityHook(raw, r.cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// agy's /new starts a new conversation in the same process and pane. The pane
// then shows only the new one. The old conversation is no longer open: a
// message for it is never typed into that pane, where the new conversation
// would read it, and its waiting messages are never handed to the new one.
func TestAgyNewConversationInSameProcessTakesThePane(t *testing.T) {
	r := idleRig(t)
	r.hookConv(t, "next", "PreInvocation", false)
	r.hookConv(t, "next", "Stop", true)
	eventually(t, "the new conversation holds the pane", func() bool {
		a := r.adapter()
		a.refresh()
		a.mu.Lock()
		defer a.mu.Unlock()
		_, next := a.peers["next"]
		return next
	})
	a := r.adapter()
	if res := a.Deliver(context.Background(), protocol.SessionInfo{NativeID: "main", PID: r.cmd.Process.Pid}, protocol.Message{ID: "m_old", Body: "to the old conversation"}); res.Delivered || res.Queued {
		t.Fatalf("delivery to the replaced conversation: %+v", res)
	}
	r.queueDirect("m_old_waiting", "waiting for the old conversation")
	a.refresh()
	if strings.Contains(r.typed(), "old conversation") {
		t.Fatalf("typed into the pane of another conversation:\n%s", r.typed())
	}
	if res := a.Deliver(context.Background(), protocol.SessionInfo{NativeID: "next", PID: r.cmd.Process.Pid}, protocol.Message{ID: "m_new", Body: "to the new conversation"}); !typedOK(res) {
		t.Fatalf("delivery to the new conversation: %+v", res)
	}
	if out, _ := json.Marshal(r.hookConv(t, "next", "PreInvocation", false)); strings.Contains(string(out), "old conversation") {
		t.Fatalf("the old conversation's message went to the new one: %s", out)
	}
}

// A subagent can hook from the main conversation's process while the main
// conversation works. Only an idle conversation gives its process to a newer
// one, so the busy main conversation stays open.
func TestAgyBusyConversationKeepsItsProcess(t *testing.T) {
	r := startAgyInHerdr(t, true)
	r.hook(t, "SessionStart", false)
	r.hook(t, "PreInvocation", false)
	r.settle(t)
	r.hookConv(t, "sub", "PreInvocation", false)
	a := r.adapter()
	a.refresh()
	a.mu.Lock()
	_, open := a.peers["main"]
	a.mu.Unlock()
	if !open {
		t.Fatal("a newer conversation in the same process closed the working main conversation")
	}
}

// The conversation agy's /new left behind is replaced at the gateway too. Its
// lead role, Agent and waiting messages move to the new conversation, and a
// later send to the old session goes to the new one with a note that says so
// (the gateway's TestMessagesToAReplacedSessionGoToItsReplacement).
func TestAgyNewConversationReplacesTheOldSession(t *testing.T) {
	r := idleRig(t)
	old := agySessionID(t, r.n.d)
	r.hookConv(t, "next", "PreInvocation", false)
	r.hookConv(t, "next", "Stop", true)
	var replacedBy string
	eventually(t, "the old session replaced at the gateway", func() bool {
		r.adapter().refresh()
		a, ok, err := r.g.gw.Store().Agent(old)
		if err != nil || !ok {
			return false
		}
		replacedBy = a.ReplacedBy
		return replacedBy != ""
	})
	r.n.d.mu.Lock()
	ls := r.n.d.sessions[key("agy", "next")]
	r.n.d.mu.Unlock()
	if ls == nil || ls.sessionID != replacedBy {
		t.Fatalf("replaced by %s, want the new conversation's session", replacedBy)
	}
}
