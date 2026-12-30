package daemon

import (
	"context"
	"encoding/json"
	"log"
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
	return startAgyOwnerRigCfg(t, nil)
}

// startAgyOwnerRigCfg is startAgyOwnerRig with an optional log buffer.
func startAgyOwnerRigCfg(t *testing.T, logs *syncBuffer) *agyOwnerRig {
	t.Helper()
	r := &agyOwnerRig{}
	r.agyHerdrRig = startAgyInHerdrCfg(t, true, func(c *Config) {
		if logs != nil {
			c.Logger = log.New(logs, "", 0)
		}
		c.testGatewayCall = r.gatewayCall
	})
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

// startAgyRealGatewayRig is an interactive agy session on a real gateway, so
// the owner-word frames the daemon sends are checked end to end.
func startAgyRealGatewayRig(t *testing.T) *agyOwnerRig {
	t.Helper()
	r := &agyOwnerRig{}
	r.agyHerdrRig = startAgyInHerdrCfg(t, true, nil)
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

// workerMain makes conversation "main" a worker conversation, as a started agy
// worker is, and runs a discovery pass while the worker holds it. The worker
// owns its session, as registerWorkerSession makes it, so discovery keeps the
// session while it refuses to register the conversation itself.
func (r *agyOwnerRig) workerMain(t *testing.T) {
	t.Helper()
	r.n.d.wmu.Lock()
	r.n.d.workers["w_test"] = &worker{id: "w_test", harness: "agy", nativeID: "main"}
	r.n.d.wmu.Unlock()
	r.n.d.mu.Lock()
	if ls := r.n.d.sessions[key("agy", "main")]; ls != nil {
		ls.owned = true
	}
	r.n.d.mu.Unlock()
	r.adapter().refresh()
}

// endWorkerMain ends the worker conversation and runs a discovery pass with the
// worker gone.
func (r *agyOwnerRig) endWorkerMain() {
	r.n.d.wmu.Lock()
	delete(r.n.d.workers, "w_test")
	r.n.d.wmu.Unlock()
	r.adapter().refresh()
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
// Stop continuation. codexFrame adds the [agent-net] marker to unmarked
// agent-net notices, and o.sent also records what was sent.
func TestAgyAgentNetTextIsNeverOwnerWords(t *testing.T) {
	r := startAgyOwnerRig(t)

	// Typed into the idle pane.
	typed := "Build finished on the Mac and the tests passed"
	typedMsg := agyNotification("m_typed", typed)
	if res := r.adapter().Deliver(context.Background(), protocol.SessionInfo{NativeID: "main", PID: r.cmd.Process.Pid}, typedMsg); !typedOK(res) {
		t.Fatalf("typing: %+v", res)
	}
	r.typedHook(t, "PreInvocation", codexFrame(typedMsg))

	// Injected by PreInvocation while the session is busy.
	injected := "Release v9 is out and the nodes are checked"
	injectedMsg := agyNotification("m_inject", injected)
	r.adapter().Deliver(context.Background(), protocol.SessionInfo{NativeID: "main", PID: r.cmd.Process.Pid}, injectedMsg)
	if out, _ := json.Marshal(r.typedHook(t, "PreInvocation", "")); !strings.Contains(string(out), injected) {
		t.Fatalf("no injection: %s", out)
	}
	r.typedHook(t, "PreInvocation", codexFrame(injectedMsg))

	// Returned by Stop as a continuation.
	continued := "CI is green on the train tip"
	continuedMsg := agyNotification("m_stop", continued)
	r.adapter().Deliver(context.Background(), protocol.SessionInfo{NativeID: "main", PID: r.cmd.Process.Pid}, continuedMsg)
	if out, _ := json.Marshal(r.typedHook(t, "Stop", "")); !strings.Contains(string(out), continued) {
		t.Fatalf("no continuation: %s", out)
	}
	r.typedHook(t, "PreInvocation", codexFrame(continuedMsg))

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
	r.workerMain(t)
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

// The owner types in agy. A session on another machine finds the quote in the
// gateway's store, and finds it again after the gateway restarts and both
// machines reconnect: the daemon sends its kept words again.
func TestAgyOwnerWordsFoundFromAnotherNodeAndAfterAGatewayRestart(t *testing.T) {
	const quote = "merge and tag 103 and 104"
	r := startAgyRealGatewayRig(t)
	other := startNode(t, r.g, nodeOpts{cmdline: "pi"})
	_, otherSID := helloPi(t, other, "lead", newRepo(t, "lab"), true)

	r.typedHook(t, "PreInvocation", quote)
	eventually(t, "the gateway keeps the agy words", func() bool {
		found, err := r.g.gw.Store().FindOwnerWords(quote)
		return err == nil && found.Found && found.Session == r.sid
	})
	src, ok := other.d.findOwnerWords(t.Context(), otherSID, "merge and tag 103")
	if !ok || src.session != r.sid {
		t.Fatalf("another node did not find the agy words: %+v %v", src, ok)
	}

	addr, dir := r.g.addr, r.g.dir
	r.g.stop()
	r.g = startGateway(t, dir, addr)
	eventually(t, "another node finds the agy words again after the gateway restart", func() bool {
		src, ok := other.d.findOwnerWords(t.Context(), otherSID, "merge and tag 103")
		return ok && src.session == r.sid
	})
}

// A dropped agy input leaves one log line with its reason, and never the text,
// so a lost owner prompt can be told apart from agent-net text. The hooks of
// one turn report the same input each time: it is one line, not one per hook.
func TestAgyDroppedOwnerInputLogsAReasonOnce(t *testing.T) {
	logs := &syncBuffer{}
	r := startAgyOwnerRigCfg(t, logs)
	r.workerMain(t)

	const (
		workerInput   = "the brief for the worker must not be logged 7c1f"
		agentInput    = "[agent-net] a peer wrote this must not be logged 7c1f"
		injectedInput = "<task-notification>run the tests must not be logged 7c1f</task-notification>"
	)
	for _, input := range []string{workerInput, agentInput} {
		r.typedHook(t, "PreInvocation", input)
		r.typedHook(t, "PreInvocation", input)
	}
	// Outside a worker, the same injected turn is dropped as not human.
	r.endWorkerMain()
	r.typedHook(t, "PreInvocation", injectedInput)
	r.typedHook(t, "PreInvocation", injectedInput)

	logText := logs.String()
	for _, reason := range []string{"a worker conversation", "agent-net sent it", "not a human prompt"} {
		if n := strings.Count(logText, reason); n != 1 {
			t.Fatalf("reason %q logged %d times, want 1:\n%s", reason, n, logText)
		}
	}
	for _, text := range []string{workerInput, agentInput, injectedInput} {
		if strings.Contains(logText, text) {
			t.Fatalf("log holds the input text %q:\n%s", text, logText)
		}
	}
}

// The same input dropped twice before its session is known is one log line:
// the next hook of the turn reports it again, but the reason is logged once.
func TestAgyDroppedOwnerInputLogsOnce(t *testing.T) {
	logs := &syncBuffer{}
	a := &agyAdapter{d: &Daemon{log: log.New(logs, "", 0)}}
	const input = "same input must not be logged 7c1f"
	for i := 0; i < 2; i++ {
		a.noteDroppedInput("main", input, "agent-net sent it")
	}
	if n := strings.Count(logs.String(), "agent-net sent it"); n != 1 {
		t.Fatalf("reason logged %d times, want 1:\n%s", n, logs.String())
	}
	if strings.Contains(logs.String(), input) {
		t.Fatalf("log holds the input text:\n%s", logs.String())
	}
}

// A prompt that reaches the daemon before discovery is logged with that reason,
// and is still kept once the session is known.
func TestAgyOwnerInputBeforeTheSessionIsKnownIsLogged(t *testing.T) {
	const input = "first prompt of the day must not be logged 7c1f"
	logs := &syncBuffer{}
	r := startAgyInHerdrCfg(t, true, func(c *Config) { c.Logger = log.New(logs, "", 0) })
	raw, _ := json.Marshal(map[string]any{"conversationId": "main", "event": "SessionStart", "workspacePaths": []string{r.cwd}, "lastUserInput": input})
	if _, err := r.n.d.antigravityHook(raw, r.cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "the session is not known yet") {
		t.Fatalf("no reason for the dropped input:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), input) {
		t.Fatalf("log holds the input text:\n%s", logs.String())
	}
	r.adapter().refresh()
	raw, _ = json.Marshal(map[string]any{"conversationId": "main", "event": "PreInvocation", "workspacePaths": []string{r.cwd}, "lastUserInput": input})
	if _, err := r.n.d.antigravityHook(raw, r.cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	r.n.d.mu.Lock()
	sid := r.n.d.sessions[key("agy", "main")].sessionID
	r.n.d.mu.Unlock()
	if !r.n.d.ownerWordsMatch(sid, input) {
		t.Fatal("the prompt was lost after the drop was logged")
	}
}
