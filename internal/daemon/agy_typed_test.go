package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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

// processInfo is herdr's answer for the pane's shell and foreground group. The
// shell is agy's parent.
func (r *agyHerdrRig) processInfo(t *testing.T, foreground string) {
	t.Helper()
	body := fmt.Sprintf(`{"result":{"process_info":{"shell_pid":%d,"foreground_processes":[%s]}}}`, os.Getpid(), foreground)
	if err := os.WriteFile(filepath.Join(r.f.dir, "info-w1:p1"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// suspend is what herdr reports once ctrl+z stopped agy: the pane's shell has
// the terminal. agy's box is still on the screen above it.
func (r *agyHerdrRig) suspend(t *testing.T) {
	t.Helper()
	r.processInfo(t, fmt.Sprintf(`{"pid":%d,"argv":["-zsh"]}`, os.Getpid()))
}

// foreground is herdr's report after fg brought agy back.
func (r *agyHerdrRig) foreground(t *testing.T) { r.f.holds(t, "w1:p1", r.cmd.Process.Pid) }

// A suspended agy leaves its shell reading the pane, which would run a typed
// message as a command. The message waits, undelivered, and is typed once agy
// is back in the foreground.
func TestAgyMessageWaitsWhileAgyIsNotInTheForeground(t *testing.T) {
	r := idleRig(t)
	r.suspend(t)
	if res := r.deliver("m_notice", "worker handed back"); !res.Queued || res.Detail == typedDetail {
		t.Fatalf("delivery to a suspended agy: %+v", res)
	}
	r.adapter().refresh()
	if r.typed() != "" || r.n.d.st.isDelivered("m_notice") {
		t.Fatalf("typed into the shell:\n%s", r.typed())
	}
	r.foreground(t)
	eventually(t, "typed after fg", func() bool {
		r.adapter().refresh()
		return strings.Contains(r.typed(), "\x1b[200~worker handed back")
	})
}

// A message typed just before agy stopped went to the shell. It is not typed
// there again, and is typed once more when agy is back.
func TestAgyTypedMessageLostToTheShellIsTypedAfterResume(t *testing.T) {
	r := idleRig(t)
	r.deliver("m_first", "first message")
	r.suspend(t)
	r.overdue()
	if n := strings.Count(r.typed(), "first message"); n != 1 || r.n.d.st.isDelivered("m_first") {
		t.Fatalf("typed %d times while suspended:\n%s", n, r.typed())
	}
	r.foreground(t)
	eventually(t, "typed again after fg", func() bool {
		r.adapter().refresh()
		return strings.Count(r.typed(), "first message") == 2
	})
}

// Nobody has checked every platform's process-info. When it fails or lists no
// foreground processes the daemon cannot tell, and types as it did before:
// holding would stall idle sessions.
func TestAgyUnknownForegroundStillTypes(t *testing.T) {
	for name, answer := range map[string]func(*testing.T, *agyHerdrRig){
		// Only the pane's report of the conversation can then find it.
		"process-info fails": func(t *testing.T, r *agyHerdrRig) {
			r.f.panes(t, `{"pane_id":"w1:p1","agent_session":{"agent":"agy","kind":"id","value":"main"}}`)
			if err := os.Remove(filepath.Join(r.f.dir, "info-w1:p1")); err != nil {
				t.Fatal(err)
			}
		},
		"empty foreground list": func(t *testing.T, r *agyHerdrRig) { r.processInfo(t, "") },
	} {
		t.Run(name, func(t *testing.T) {
			r := idleRig(t)
			answer(t, r)
			if res := r.deliver("m_notice", "worker handed back"); !typedOK(res) {
				t.Fatalf("delivery: %+v", res)
			}
		})
	}
}

// A held message must show why in the daemon log, so a platform whose herdr
// names the foreground differently can be seen. One line each time typing
// starts to be held, not one per discovery pass.
func TestAgyHeldTypingIsLoggedOncePerStateChange(t *testing.T) {
	r := idleRig(t)
	want := fmt.Sprintf("conversation main, agy pid %d): not in the foreground of pane w1:p1, which has %d \"-zsh\"", r.cmd.Process.Pid, os.Getpid())
	lines := func() int { return strings.Count(r.n.logs.String(), want) }
	r.suspend(t)
	r.deliver("m_first", "first message")
	r.adapter().refresh()
	r.adapter().refresh()
	if n := lines(); n != 1 {
		t.Fatalf("%d log lines while held, want 1:\n%s", n, r.n.logs.String())
	}
	r.foreground(t)
	eventually(t, "typed after fg", func() bool {
		r.adapter().refresh()
		return strings.Contains(r.typed(), "first message")
	})
	r.suspend(t)
	r.overdue()
	if n := lines(); n != 2 {
		t.Fatalf("%d log lines after a second hold, want 2:\n%s", n, r.n.logs.String())
	}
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
	// A discovery pass after the confirmation window reclaims the idle pane.
	// Its loop can type the retry after the pass this test starts has returned.
	a := r.adapter()
	// Hold the retyped send-text after its pass claimed the turn. The pass holds
	// checkMu while it runs, so no later overdue pass can give the message back
	// while the clock still makes the retyped turn overdue.
	r.gateText(t, 2)
	a.skew.Add(int64(time.Hour))
	a.wake()
	eventually(t, "the retyped message is held at send-text", func() bool {
		_, err := os.Stat(r.readFlag("paused-text", 2))
		return err == nil
	})
	// The retype's claim is stamped with the skewed clock. Put the clock back
	// so the claimed turn stays unconfirmed, and not overdue, until the hook.
	a.skew.Store(0)
	r.releaseText(2)
	eventually(t, "the lost message typed again", func() bool {
		return strings.Count(r.typed(), "\x1b[200~first message") >= 2
	})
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

// A notice that arrives while a lost turn is typed again waits for the hook of
// that turn. Another typing pass can start while the first one claims the turn.
// It must leave the queue alone until the claim is made, or the notice is typed
// into the same turn and the hook never hands it to agy.
func TestAgyNoticeWaitsWhileTheLostTurnIsClaimed(t *testing.T) {
	r := idleRig(t)
	r.deliver("m_first", "first message")
	r.deliver("m_notice", "worker handed back")
	// The overdue pass reads the pane to check the typed turn, then reads it
	// again to claim the turn that types the message. That second read is held.
	// It is the pass's only screen read before the claim.
	claim := r.screenReads() + 2
	r.gateRead(t, claim)
	// Hold the send-text too, after the claim is stamped, so the tested pass
	// owns both locks while the test puts the clock back and no later overdue
	// pass can give the retyped message back before the hook.
	r.gateText(t, 2)
	// The pass is the discovery loop's, as every overdue pass is in production,
	// and not one this test waits on. The loop owns the claim until it types.
	a := r.adapter()
	a.skew.Add(int64(time.Hour))
	a.wake()
	eventually(t, "the claim of the retyped message is held", func() bool {
		_, err := os.Stat(r.readFlag("paused", claim))
		return err == nil
	})
	// Another typing pass now finds the first one's claim in progress. It must
	// leave the notice for that turn's hook.
	r.adapter().refresh()
	if strings.Contains(r.typed(), "worker handed back") {
		t.Fatalf("the notice was typed into the lost turn:\n%s", r.typed())
	}
	r.releaseRead(claim)
	eventually(t, "the retyped message is held at send-text", func() bool {
		_, err := os.Stat(r.readFlag("paused-text", 2))
		return err == nil
	})
	a.skew.Store(0)
	r.releaseText(2)
	// The loop outlives this test's refresh, so wait for the retyped message
	// rather than assume the refresh typed it before it returned.
	eventually(t, "the lost message typed again", func() bool {
		return strings.Count(r.typed(), "\x1b[200~first message") >= 2
	})
	if n := strings.Count(r.typed(), "\x1b[200~first message"); n != 2 {
		t.Fatalf("typed %d times, want 2:\n%s", n, r.typed())
	}
	out, _ := json.Marshal(r.hook(t, "PreInvocation", false))
	if !strings.Contains(string(out), "worker handed back") {
		t.Fatalf("hook of the typed turn: %s", out)
	}
}

// gateRead holds the fake herdr's screen read number n until releaseRead. The
// hold ends with the test, so a failing test does not leave a read blocked.
func (r *agyHerdrRig) gateRead(t *testing.T, n int) {
	t.Helper()
	gate := r.readFlag("gate", n)
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(gate) })
}

// releaseRead lets the held screen read number n return.
func (r *agyHerdrRig) releaseRead(n int) { _ = os.Remove(r.readFlag("gate", n)) }

// gateText holds the fake herdr's send-text number n until releaseText. The
// hold ends with the test, so a failing test does not leave a send blocked.
func (r *agyHerdrRig) gateText(t *testing.T, n int) {
	t.Helper()
	gate := r.readFlag("gate-text", n)
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(gate) })
}

// releaseText lets the held send-text number n return.
func (r *agyHerdrRig) releaseText(n int) { _ = os.Remove(r.readFlag("gate-text", n)) }

// readFlag is the file of name and number n in the fake herdr's folder: a
// screen read's or send-text's gate, or the paused flag it writes.
func (r *agyHerdrRig) readFlag(name string, n int) string {
	return filepath.Join(r.f.dir, fmt.Sprintf("%s-%d", name, n))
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
	a.skew.Add(int64(time.Hour))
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
	before, ok, err := r.g.gw.Store().Agent(old)
	if err != nil || !ok {
		t.Fatalf("read the old session: %v %v", ok, err)
	}
	if !before.RepoLead || before.AgentID == "" {
		t.Fatalf("this test needs the old conversation to lead its project: %+v", before)
	}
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
	after, ok, err := r.g.gw.Store().Agent(replacedBy)
	if err != nil || !ok {
		t.Fatalf("read the new session: %v %v", ok, err)
	}
	if after.AgentID != before.AgentID || !after.RepoLead {
		t.Fatalf("the new conversation holds Agent %q (lead=%v), want the old session's Agent %q, and its lead place",
			after.AgentID, after.RepoLead, before.AgentID)
	}
}

// replacedBy refreshes until the gateway shows old replaced, and returns the
// replacing session's ID.
func (r *agyHerdrRig) replacedBy(t *testing.T, old string) string {
	t.Helper()
	var id string
	eventually(t, "the old session replaced at the gateway", func() bool {
		r.adapter().refresh()
		a, ok, err := r.g.gw.Store().Agent(old)
		if err == nil && ok {
			id = a.ReplacedBy
		}
		return id != ""
	})
	return id
}

// An upgrade restarts the daemon with both conversations of one agy process
// saved. The new daemon never registered the older one, and still has to move
// its lead role and Agent to the conversation in the pane.
func TestAgyReplacesTheOldSessionAfterRestart(t *testing.T) {
	r := idleRig(t)
	old := agySessionID(t, r.n.d)
	r.n.d.mu.Lock()
	row := agyMainOf("next", r.n.d.agyEvents["main"])
	r.n.d.mu.Unlock()
	row.At = row.At.Add(time.Second)
	if err := r.n.d.st.saveAgyMain(row); err != nil {
		t.Fatal(err)
	}
	before, _, err := r.g.gw.Store().Agent(old)
	if err != nil {
		t.Fatal(err)
	}
	// Make the old session the lead, as uadd3's was.
	waitGraphCutover(t, r.g)
	ref := protocol.GraphRef{Kind: "agent", ID: before.AgentID}
	if err := r.g.gw.Store().SetLead(protocol.LeadSetRequest{Ref: ref, Lead: &protocol.GraphRef{Kind: "session", ID: old}}, "owner", false); err != nil {
		t.Fatal(err)
	}
	r.n.restart()
	now := r.replacedBy(t, old)
	// Only the list carries the Agent's lead.
	list, err := r.g.gw.Store().Agents(protocol.QueryAgents{Harness: "agy"})
	if err != nil {
		t.Fatal(err)
	}
	var after protocol.AgentView
	for _, v := range list {
		if v.SessionID == now {
			after = v
		}
	}
	if after.NativeID != "next" || after.AgentName == "" || after.AgentName != before.AgentName || after.AgentLeadSession != now {
		t.Fatalf("replacement %q agent %q lead %q, want agent %q led by %s", after.NativeID, after.AgentName, after.AgentLeadSession, before.AgentName, now)
	}
}

// An interrupted turn sends no Stop, so the conversation /new leaves behind
// can look busy for ever. It is replaced once the newer one has rested for the
// settle, and a later turn of the newer one does not bring it back.
func TestAgyInterruptedConversationIsReplacedAfterTheSettle(t *testing.T) {
	r := startAgyInHerdr(t, true)
	r.hook(t, "SessionStart", false)
	r.hook(t, "PreInvocation", false)
	r.settle(t)
	old := agySessionID(t, r.n.d)
	r.hookConv(t, "next", "PreInvocation", false)
	r.hookConv(t, "next", "Stop", true)
	a := r.adapter()
	open := func() bool {
		a.refresh()
		a.mu.Lock()
		defer a.mu.Unlock()
		_, ok := a.peers["main"]
		return ok
	}
	if !open() {
		t.Fatal("closed before the settle")
	}
	a.skew.Add(int64(agyInterruptedSettle))
	r.replacedBy(t, old)
	r.hookConv(t, "next", "PreInvocation", false)
	if open() {
		t.Fatal("the replaced conversation came back when the new one worked")
	}
}

// A conversation the gateway shows replaced can be opened again in agy, after
// a daemon restart that forgot the move. The conversation that replaced it is
// not then replaced by it, which would make each point at the other.
func TestAgyReplacedConversationTakesNothingBack(t *testing.T) {
	r := idleRig(t)
	old := agySessionID(t, r.n.d)
	r.hookConv(t, "next", "PreInvocation", false)
	r.hookConv(t, "next", "Stop", true)
	now := r.replacedBy(t, old)
	eventually(t, "the finished move's row dropped", func() bool {
		r.adapter().refresh()
		rows, err := r.n.d.st.agyMains()
		return err == nil && len(rows) == 1
	})
	r.n.restart()
	eventually(t, "the new conversation registered again", func() bool { return r.n.d.SessionID("agy", "next") == now })
	r.hook(t, "PreInvocation", false)
	r.hook(t, "Stop", true)
	eventually(t, "the move decided", func() bool {
		a := r.adapter()
		a.refresh()
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.moves["next"] != nil && a.moves["next"].done
	})
	got, _, err := r.g.gw.Store().Agent(now)
	if err != nil {
		t.Fatal(err)
	}
	if got.ReplacedBy != "" {
		t.Fatalf("the new conversation was replaced by %s", got.ReplacedBy)
	}
}

// A move waits for the gateway. Until it is done the old conversation stays
// saved, so a second restart does not forget it. The saved time is that of the
// latest hook, which decides the conversation in the pane after a restart.
func TestAgyUnmovedConversationStaysSaved(t *testing.T) {
	d, _ := newOfflineDaemon(t)
	cwd := t.TempDir()
	cmd := fakeInteractiveAgy(t, cwd, nil)
	r := &agyHerdrRig{n: &node{d: d}, cmd: cmd, cwd: cwd}
	r.hookConv(t, "main", "Stop", true)
	a := r.adapter()
	a.refresh()
	r.hookConv(t, "next", "Stop", true)
	a.refresh()
	later := time.Now().Add(time.Minute).Truncate(time.Second)
	d.mu.Lock()
	e := d.agyEvents["next"]
	e.Time = later
	d.agyEvents["next"] = e
	d.mu.Unlock()
	a.refresh()
	rows, err := d.st.agyMains()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].ConversationID != "main" || !rows[1].At.Equal(later) {
		t.Fatalf("saved: %+v", rows)
	}
}
