package daemon

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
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
