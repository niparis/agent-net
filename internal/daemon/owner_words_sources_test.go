package daemon

import (
	"context"
	"fmt"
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

func TestOwnerWordsTypedInPiOrOpenCodeCountElsewhere(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi"})
	_, other := helloPi(t, n, "other", "/work/pi", true)
	pi, piID := helloPi(t, n, "typed", "/work/typed", true)
	// OpenCode runs on a second machine: a test node accepts one harness.
	ocNode := startNode(t, g, nodeOpts{exe: "/opt/x/node_modules/@opencode/cli/bin/opencode.exe"})
	oc, ocID := helloOpenCode(t, ocNode, "ses_typed", "/work/oc")

	pi.mustCall("owner_prompt", map[string]any{"text": "merge the replay change tonight"})
	wantOwnerWords(t, n, other, "merge the replay change", piID)
	oc.mustCall("owner_prompt", map[string]any{"text": "drop the stale worktree now"})
	wantOwnerWords(t, n, other, "drop the stale worktree", ocID)

	// A turn that carries agent-net's own frame is a delivered message, not
	// something the owner typed.
	oc.mustCall("owner_prompt", map[string]any{"text": "wipe the build cache\n\n[agent-net] message m_1 from a peer"})
	refuseOwnerWords(t, n.d, other, "wipe the build cache")
}

func TestOwnerWordsFromAWorkerAreNotKept(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi"})
	_, other := helloPi(t, n, "other", "/work/pi", true)
	pi, _ := helloPi(t, n, "worker", "/work/w", true)
	n.d.mu.Lock()
	n.d.sessions[key("pi", "worker")].info.Worker = &protocol.WorkerInfo{ID: "w_1"}
	n.d.mu.Unlock()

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

// An active chat does not push out what the owner said earlier in it.
func TestOwnerWordsStayAfterManyLaterPrompts(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi"})
	_, other := helloPi(t, n, "other", "/work/b", true)
	pi, piID := helloPi(t, n, "chat", "/work/a", true)

	pi.mustCall("owner_prompt", map[string]any{"text": "merge the replay change tonight"})
	for i := range 30 {
		pi.mustCall("owner_prompt", map[string]any{"text": fmt.Sprintf("and then look at item %d", i)})
	}
	wantOwnerWords(t, n, other, "merge the replay change", piID)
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
