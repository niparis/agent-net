package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// agyOwnerRig is an interactive agy session in the herdr rig with a fake
// gateway call that records what the daemon sends about the owner's words.
type agyOwnerRig struct {
	*agyHerdrRig
	sid string

	mu   sync.Mutex
	kept []protocol.OwnerWordsKeep
	uses []map[string]any
}

// gatewayCall records what the daemon sends about the owner's words. The
// daemon's goroutines call it, so it locks.
func (r *agyOwnerRig) gatewayCall(_ context.Context, typ string, params any) (json.RawMessage, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch typ {
	case protocol.FrameOwnerWordsKeep:
		r.kept = append(r.kept, params.(protocol.OwnerWordsKeep))
		return json.RawMessage(`{}`), true, nil
	case "session.owner_use":
		r.uses = append(r.uses, params.(map[string]any))
		return json.RawMessage(`{}`), true, nil
	}
	return nil, false, nil
}

// The fake is set before the daemon starts. Start sets the daemon's context,
// so the test does not replace it: a write after start races with the link
// goroutine, which reads it.
func startAgyOwnerRig(t *testing.T) *agyOwnerRig {
	t.Helper()
	r := &agyOwnerRig{}
	r.agyHerdrRig = startAgyInHerdrCfg(t, true, func(c *Config) { c.testGatewayCall = r.gatewayCall })
	r.hook(t, "SessionStart", false)
	r.hook(t, "Stop", true)
	r.adapter().refresh()
	r.n.d.mu.Lock()
	r.sid = r.n.d.sessions[key("agy", "main")].sessionID
	r.n.d.mu.Unlock()
	if r.sid == "" {
		t.Fatal("agy session has no ID")
	}
	return r
}

// typedHook is an agy hook that carries lastUserInput, as agy sends it.
func (r *agyOwnerRig) typedHook(t *testing.T, event, input string) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"conversationId": "main", "event": event, "workspacePaths": []string{r.cwd}, "lastUserInput": input})
	out, err := r.n.d.antigravityHook(raw, r.cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (r *agyOwnerRig) counts() (kept, uses int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.kept), len(r.uses)
}

func agyNotification(id, body string) protocol.Message {
	return protocol.Message{ID: id, Body: body, From: "agent-net", FromHarness: "agent-net", Type: protocol.TypeNotification}
}

// What the owner types in agy reaches the hook as lastUserInput. It counts as
// his words for the session, goes to the gateway, and ends the session's wait,
// as a prompt typed in Claude does. The same input on every hook of the turn
// is one prompt.
func TestAgyOwnerInputIsOwnerWords(t *testing.T) {
	r := startAgyOwnerRig(t)
	const quote = "start a worker on the mac for the uadd3 fix"
	r.n.d.mu.Lock()
	r.n.d.sessions[key("agy", "main")].info.Waiting = &protocol.Waiting{Kind: "question", Text: "which machine?"}
	r.n.d.mu.Unlock()

	r.typedHook(t, "PreInvocation", quote)
	r.typedHook(t, "PreInvocation", quote)
	r.typedHook(t, "Stop", quote)
	// A machine sends its kept words again when it reconnects (runLink starts
	// refillOwnerWords after the link is up). The gateway keeps the prompt
	// once, so the test waits for the gateway to hold the words, not for one
	// call. Calling the refill here makes that second send certain.
	r.n.d.refillOwnerWords(t.Context())

	if !r.n.d.ownerWordsMatch(r.sid, quote) {
		t.Fatal("the prompt the owner typed in agy is not his words")
	}
	eventually(t, "the daemon told the gateway", func() bool { k, u := r.counts(); return k >= 1 && u == 1 })
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, k := range r.kept {
		if k.Session != r.sid || k.Text != quote {
			t.Fatalf("kept at the gateway: %+v", k)
		}
	}
	if r.uses[0]["prompt"] != true || r.uses[0]["text"] != quote {
		t.Fatalf("owner use: %+v", r.uses[0])
	}
	r.n.d.mu.Lock()
	waiting := r.n.d.sessions[key("agy", "main")].info.Waiting
	r.n.d.mu.Unlock()
	if waiting != nil {
		t.Fatalf("the owner typed and the wait is still open: %+v", waiting)
	}
}

// Text agent-net puts into the session is not the owner's, whichever way it
// gets there: typed into the pane, injected by PreInvocation, or returned by a
// Stop continuation. The bodies carry no [agent-net] marker, so only the record
// of what agent-net sent can tell them from the owner.
func TestAgyAgentNetTextIsNeverOwnerWords(t *testing.T) {
	r := startAgyOwnerRig(t)

	// Typed into the idle pane.
	typed := "Build finished on the Mac and the tests passed"
	if res := r.adapter().Deliver(context.Background(), protocol.SessionInfo{NativeID: "main", PID: r.cmd.Process.Pid}, agyNotification("m_typed", typed)); !res.Delivered {
		t.Fatalf("typing: %+v", res)
	}
	r.typedHook(t, "PreInvocation", typed)

	// Injected by PreInvocation while the session is busy.
	injected := "Release v9 is out and the nodes are checked"
	r.adapter().Deliver(context.Background(), protocol.SessionInfo{NativeID: "main", PID: r.cmd.Process.Pid}, agyNotification("m_inject", injected))
	if out, _ := json.Marshal(r.typedHook(t, "PreInvocation", "")); !strings.Contains(string(out), injected) {
		t.Fatalf("no injection: %s", out)
	}
	r.typedHook(t, "PreInvocation", injected)

	// Returned by Stop as a continuation.
	continued := "CI is green on the train tip"
	r.adapter().Deliver(context.Background(), protocol.SessionInfo{NativeID: "main", PID: r.cmd.Process.Pid}, agyNotification("m_stop", continued))
	if out, _ := json.Marshal(r.typedHook(t, "Stop", "")); !strings.Contains(string(out), continued) {
		t.Fatalf("no continuation: %s", out)
	}
	r.typedHook(t, "PreInvocation", continued)

	// A frame with its marker is refused too.
	r.typedHook(t, "PreInvocation", "[agent-net] a peer wrote this")

	for _, text := range []string{typed, injected, continued, "[agent-net] a peer wrote this"} {
		if r.n.d.ownerWordsMatch(r.sid, text) {
			t.Errorf("agent-net text %q counts as owner words", text)
		}
	}
	r.n.d.bg.Wait()
	if k, u := r.counts(); k != 0 || u != 0 {
		t.Fatalf("agent-net text reached the gateway as the owner's: %d kept, %d uses", k, u)
	}
	// The owner still counts after agent-net spoke.
	r.typedHook(t, "PreInvocation", "no, use the linux box")
	if !r.n.d.ownerWordsMatch(r.sid, "use the linux box") {
		t.Fatal("the owner's prompt after agent-net text is lost")
	}
}

// A worker conversation is run by agent-net: nothing in it is the owner's.
func TestAgyWorkerConversationRecordsNoOwnerWords(t *testing.T) {
	r := startAgyOwnerRig(t)
	r.n.d.wmu.Lock()
	r.n.d.workers["w_test"] = &worker{id: "w_test", harness: "agy", nativeID: "main"}
	r.n.d.wmu.Unlock()
	r.typedHook(t, "PreInvocation", "the brief for the worker")
	if r.n.d.ownerWordsMatch(r.sid, "the brief for the worker") {
		t.Fatal("a worker's input counts as owner words")
	}
	r.n.d.bg.Wait()
	if k, u := r.counts(); k != 0 || u != 0 {
		t.Fatalf("a worker's input reached the gateway: %d kept, %d uses", k, u)
	}
}

// agy runs the plugin's hook for SessionStart before its session is known to
// the daemon. The prompt is read again on the next hook, not lost.
func TestAgyOwnerInputBeforeTheSessionIsKnownIsKept(t *testing.T) {
	r := startAgyInHerdr(t, true)
	raw, _ := json.Marshal(map[string]any{"conversationId": "main", "event": "SessionStart", "workspacePaths": []string{r.cwd}, "lastUserInput": "first prompt of the day"})
	if _, err := r.n.d.antigravityHook(raw, r.cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	r.adapter().refresh()
	raw, _ = json.Marshal(map[string]any{"conversationId": "main", "event": "PreInvocation", "workspacePaths": []string{r.cwd}, "lastUserInput": "first prompt of the day"})
	if _, err := r.n.d.antigravityHook(raw, r.cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	r.n.d.mu.Lock()
	sid := r.n.d.sessions[key("agy", "main")].sessionID
	r.n.d.mu.Unlock()
	if !r.n.d.ownerWordsMatch(sid, "first prompt of the day") {
		t.Fatal("the first prompt was lost")
	}
}
