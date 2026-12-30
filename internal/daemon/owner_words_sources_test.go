package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The owner's words count wherever he gave them. Each test gives them in one
// place and looks them up as another session.

// wantOwnerWords waits until caller finds the quote and is told where the
// owner gave it.
func wantOwnerWords(t *testing.T, n *node, caller, quote, givenIn string) {
	t.Helper()
	eventually(t, "the quote counts for another session", func() bool {
		src, ok, err := n.d.checkOwnerWords(context.Background(), caller, quote)
		return err == nil && ok && src.session == givenIn
	})
}

func refuseOwnerWords(t *testing.T, d *Daemon, caller, quote string) {
	t.Helper()
	if src, ok, _ := d.checkOwnerWords(context.Background(), caller, quote); ok {
		t.Fatalf("%q counted as the owner's words from %s", quote, src.session)
	}
}

func TestOwnerWordsTypedInCodexCountElsewhere(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	f.set(fakeThread{ID: "t1", Cwd: "/work/a", Name: "alpha", Status: "idle", Source: "cli"})
	n := codexNode(t, g, f)
	_, other := helloPi(t, n, "other", "/work/pi", true)
	eventually(t, "the thread is a session", func() bool { return n.d.SessionID("codex", "t1") != "" })

	f.notifyWith("item/started", map[string]any{"threadId": "t1", "item": map[string]any{"type": "userMessage", "clientId": nil,
		"content": []map[string]any{{"type": "text", "text": "merge the replay change tonight"}}}})
	wantOwnerWords(t, n, other, "merge the replay change", n.d.SessionID("codex", "t1"))
}

// A prompt typed in the real Codex terminal carries a UUID clientId, while
// messages agent-net queues or steers carry an agent-net message ID (m_...).
func TestOwnerWordsTypedInCodexWithUUIDClientID(t *testing.T) {
	t.Parallel()
	logs := &syncBuffer{}
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	f.set(fakeThread{ID: "t1", Cwd: "/work/a", Name: "alpha", Status: "idle", Source: "cli"})
	n := startNode(t, g, nodeOpts{cmdline: "pi", cfg: func(c *Config) {
		c.CodexHome = f.home
		c.CodexInterval = time.Second
		c.Logger = log.New(logs, "", 0)
	}})
	_, other := helloPi(t, n, "other", "/work/pi", true)
	eventually(t, "the thread is a session", func() bool { return n.d.SessionID("codex", "t1") != "" })
	codexID := n.d.SessionID("codex", "t1")

	const (
		typedText   = "approve the asset export tonight"
		agentMsgID  = "m_0123456789abcdef"
		agentText   = "from agent-net without marker must not log 9e2a"
		markerText  = "peer body [agent-net] footer must not log 9e2a"
		uuidClient1 = "920e187f-ef11-45e6-be7a-a10ba841577e"
		uuidClient2 = "b76693fb-d582-45b2-b96f-98c4c8cd8a91"
	)

	// UUID clientId from the Codex terminal is kept as the owner's words.
	f.notifyWith("item/started", map[string]any{"threadId": "t1", "item": map[string]any{
		"type":     "userMessage",
		"clientId": uuidClient1,
		"content":  []map[string]any{{"type": "text", "text": typedText}},
	}})
	wantOwnerWords(t, n, other, "approve the asset export", codexID)

	// An agent-net message ID is refused even without the [agent-net] marker.
	f.notifyWith("item/started", map[string]any{"threadId": "t1", "item": map[string]any{
		"type":     "userMessage",
		"clientId": agentMsgID,
		"content":  []map[string]any{{"type": "text", "text": agentText}},
	}})
	// Text containing [agent-net] is refused even with a UUID clientId.
	f.notifyWith("item/started", map[string]any{"threadId": "t1", "item": map[string]any{
		"type":     "userMessage",
		"clientId": uuidClient2,
		"content":  []map[string]any{{"type": "text", "text": markerText}},
	}})
	refuseOwnerWords(t, n.d, other, "from agent-net without marker")
	refuseOwnerWords(t, n.d, other, "peer body")

	eventually(t, "dropped reasons are logged", func() bool {
		s := logs.String()
		return strings.Contains(s, "agent-net sent it") && strings.Contains(s, "agent-net marker")
	})
	for _, secret := range []string{agentText, markerText} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("log holds prompt text %q:\n%s", secret, logs.String())
		}
	}
}

// A dropped Codex prompt logs its reason once per prompt without its text.
func TestCodexDroppedOwnerPromptLogsOnce(t *testing.T) {
	t.Parallel()
	logs := &syncBuffer{}
	d := stateDaemon(t, t.TempDir(), t.TempDir())
	d.log = log.New(logs, "", 0)
	a := newCodexAdapter(d)
	const (
		unknownText  = "unknown thread prompt must not log 4b1c"
		injectedText = "<task-notification>run checks must not log 4b1c</task-notification>"
		msgID        = "m_fedcba9876543210"
		queuedText   = "queued by agent-net must not log 4b1c"
	)
	send := func(thread string, clientID *string, text string) {
		raw, err := json.Marshal(map[string]any{
			"threadId": thread,
			"item": map[string]any{
				"type":     "userMessage",
				"clientId": clientID,
				"content":  []map[string]any{{"type": "text", "text": text}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		a.onUserMessage(raw)
	}
	uuid := "1ba400e8-c269-46fd-8fbc-b9affa3397a2"
	id := msgID
	send("t-unknown", &uuid, unknownText)
	send("t-unknown", &uuid, unknownText)
	send("t-inj", &uuid, injectedText)
	send("t-inj", &uuid, injectedText)
	send("t-msg", &id, queuedText)
	send("t-msg", &id, queuedText)

	got := logs.String()
	for _, reason := range []string{"the session is not known yet", "not a human prompt", "agent-net sent it"} {
		if n := strings.Count(got, reason); n != 1 {
			t.Fatalf("reason %q logged %d times, want 1:\n%s", reason, n, got)
		}
	}
	for _, secret := range []string{unknownText, injectedText, queuedText} {
		if strings.Contains(got, secret) {
			t.Fatalf("log holds prompt text %q:\n%s", secret, got)
		}
	}
}

// Pi gives a prompt argument of a program the same event as a typed line, so
// no Pi prompt counts (decision 0215).
func TestPiPromptIsNotTheOwnersWords(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi"})
	_, other := helloPi(t, n, "other", "/work/pi", true)
	pi, _ := helloPi(t, n, "typed", "/work/typed", true)

	pi.mustCall("owner_prompt", map[string]any{"text": "merge the replay change tonight"})
	refuseOwnerWords(t, n.d, other, "merge the replay change")
}

func TestOwnerMessageCountsForAnotherSession(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi"})
	_, to := helloPi(t, n, "to", "/work/a", true)
	_, other := helloPi(t, n, "other", "/work/b", true)

	cliClient(t, n).mustCall(protocol.OpSend, protocol.OwnerSendRequest{To: to, Body: "ship the replay change after lunch"})
	wantOwnerWords(t, n, other, "ship the replay change", to)
}

// The gateway's store holds a picked label to the same whole match.
func TestOwnerPickCountsOnlyWholeOnAnotherMachine(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi"})
	_, caller := helloPi(t, n, "caller", "/work/b", true)
	pickedOn := startNode(t, g, nodeOpts{cmdline: "pi"})
	_, pickedIn := helloPi(t, pickedOn, "lead", "/work/a", true)

	pickedOn.d.rememberOwnerPick(pickedIn, "No, do not delete the branch", time.Now())
	wantOwnerWords(t, n, caller, "No, do not delete the branch", pickedIn)
	refuseOwnerWords(t, n.d, caller, "delete the branch")
}

// An active chat does not push out what the owner said earlier in it.
func TestOwnerWordsStayAfterManyLaterPrompts(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi"})
	_, other := helloPi(t, n, "other", "/work/b", true)
	_, chat := helloPi(t, n, "chat", "/work/a", true)

	n.d.rememberOwnerPrompt(chat, "merge the replay change tonight")
	for i := range 30 {
		n.d.rememberOwnerPrompt(chat, fmt.Sprintf("and then look at item %d", i))
	}
	wantOwnerWords(t, n, other, "merge the replay change", chat)
}

// The owner's words count for a day, on this machine and at the gateway.
func TestOwnerWordsCountForADay(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi"})
	_, caller := helloPi(t, n, "caller", "/work/b", true)
	typedOn := startNode(t, g, nodeOpts{cmdline: "pi"})
	_, typedIn := helloPi(t, typedOn, "lead", "/work/a", true)

	typedOn.d.rememberOwnerPromptAt(typedIn, "merge the replay change tonight", time.Now().Add(-23*time.Hour))
	typedOn.d.rememberOwnerPromptAt(typedIn, "drop the stale worktree now", time.Now().Add(-25*time.Hour))
	wantOwnerWords(t, n, caller, "merge the replay change", typedIn)
	refuseOwnerWords(t, n.d, caller, "drop the stale worktree")
	refuseOwnerWords(t, typedOn.d, typedIn, "drop the stale worktree")
}
