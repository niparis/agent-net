package daemon

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

type ctoLogBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *ctoLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}
func (b *ctoLogBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

// The CTO's Codex thread stays on the shared app server over a daemon restart,
// and the next messages go to the same conversation.
func TestCTOCodexWakeAfterDaemonRestart(t *testing.T) {
	n, f, logs := startCodexCTONode(t)
	cli := cliClient(t, n)
	setCTOHarness(t, cli, "codex", "gpt-fake")
	thread := ctoSendID(t, cli, "initial")
	n.restart()
	cli = cliClient(t, n)
	eventually(t, "the CTO is running after the restart", func() bool { return n.d.ctoRunning() })
	if again := ctoSendID(t, cli, "after the restart"); again != thread {
		t.Fatalf("the restart changed the conversation: %s, want %s", again, thread)
	}
	if q := f.queue(); len(q) != 2 || q[1].Thread != thread {
		t.Fatalf("queued %v", q)
	}
	if got := strings.Count(logs.String(), "cto.start harness=codex"); got != 2 {
		t.Fatalf("starts = %d, want 2:\n%s", got, logs.String())
	}
}

func TestCTOClaudeWakeAfterHarnessSwitch(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	sessions, _ := useFakeClaude(t)
	logs := &ctoLogBuffer{}
	adapter := &recordingCTOClaude{fsClaudeAdapter: &fsClaudeAdapter{dir: sessions}, received: make(chan string, 10)}
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi", detect: fakeInventory, interval: time.Hour, logger: log.New(logs, "", 0), cfg: func(c *Config) {
		c.ClaudeSessionsDir = sessions
		c.Adapters = append(c.Adapters, adapter)
		c.HarnessPaths = map[string]string{"claude": os.Args[0], "codex": os.Args[0]}
	}})
	cli := cliClient(t, n)
	peer, peerID := helloPi(t, n, "claude-wake-peer", "/w/peer", true)
	harness := "claude"
	cli.mustCall("cto_settings", protocol.CTOSettingsRequest{Harness: &harness})
	cli.mustCall("cto_send", map[string]string{"text": "initial"})
	<-adapter.received
	id := n.d.ctoSessionID()
	root, _, err := g.gw.Store().StoreMessage(protocol.MsgSend{Sender: id, Recipient: peerID, Body: "question"})
	if err != nil {
		t.Fatal(err)
	}
	old, err := n.d.claudeCTOSession()
	if err != nil || old == "" {
		t.Fatalf("Claude conversation: %q %v", old, err)
	}
	harness = "codex"
	cli.mustCall("cto_settings", protocol.CTOSettingsRequest{Harness: &harness})
	harness = "claude"
	cli.mustCall("cto_settings", protocol.CTOSettingsRequest{Harness: &harness})
	eventually(t, "switched CTO dormant", func() bool { a, _, _ := g.gw.Store().Agent(id); return a.Online && a.Status == "dormant" })
	peer.mustCall("reply", map[string]string{"message_id": root.ID, "body": "wake Claude"})
	select {
	case text := <-adapter.received:
		if !strings.Contains(text, "wake Claude") {
			t.Fatalf("wrong text: %q", text)
		}
	case <-time.After(scaled(10 * time.Second)):
		t.Fatal("message did not wake Claude")
	}
	got, err := n.d.claudeCTOSession()
	if err != nil || got == "" || got == old {
		t.Fatalf("a switch back to Claude starts it fresh: %q %v, want not %q", got, err, old)
	}
	fresh := got
	eventually(t, "Claude awake", func() bool { a, _, _ := g.gw.Store().Agent(id); return a.Online && a.Status == "idle" })
	// Discovery notices a failed background job even if nobody opens the CTO.
	n.d.cto.mu.Lock()
	ref := n.d.claudeCTOJobID
	n.d.cto.mu.Unlock()
	job := filepath.Join(filepath.Dir(sessions), "jobs", ref)
	if err := os.MkdirAll(job, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(job, "state.json"), []byte(`{"state":"crashed","detail":"fake job failed"}`), 0600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "Claude crash logged", func() bool { return strings.Contains(logs.String(), "cto.crash harness=claude") })
	if !strings.Contains(logs.String(), `detail="fake job failed"`) {
		t.Fatalf("crash detail missing: %s", logs.String())
	}
	eventually(t, "crashed Claude dormant", func() bool { a, _, _ := g.gw.Store().Agent(id); return a.Online && a.Status == "dormant" })
	peer.mustCall("reply", map[string]string{"message_id": root.ID, "body": "wake crashed Claude"})
	select {
	case text := <-adapter.received:
		if !strings.Contains(text, "wake crashed Claude") {
			t.Fatalf("wrong text: %q", text)
		}
	case <-time.After(scaled(10 * time.Second)):
		t.Fatal("message did not wake crashed Claude")
	}
	got, err = n.d.claudeCTOSession()
	if err != nil || got != fresh {
		t.Fatalf("Claude conversation changed after crash: %q %v", got, err)
	}
	lines := logs.String()
	for _, want := range []struct {
		text  string
		count int
	}{
		{"cto.start harness=claude", 3}, {"cto.stop harness=claude reason=harness_switch", 1},
		{"cto.wake trigger=owner harness=claude", 1}, {"cto.wake trigger=agent harness=claude", 2},
		{"cto.crash harness=claude", 1}, {"cto.stop harness=claude reason=job_ended", 1},
	} {
		if count := strings.Count(lines, want.text); count != want.count {
			t.Errorf("%q occurred %d times, want %d:\n%s", want.text, count, want.count, lines)
		}
	}
}

// A CTO whose thread the app server dropped wakes on an owner or a bot
// message, and a bot's text is framed as peer input.
func TestCTOWakeForOwnerAndBot(t *testing.T) {
	n, f, logs := startCodexCTONode(t)
	cli := cliClient(t, n)
	setCTOHarness(t, cli, "codex", "gpt-fake")
	thread := ctoSendID(t, cli, "initial")
	id := n.d.ctoSessionID()
	drop := func() {
		t.Helper()
		f.remove(thread)
		a := n.d.codexAdapter()
		eventually(t, "the thread is not loaded", func() bool {
			select {
			case a.kick <- struct{}{}:
			default:
			}
			return !n.d.ctoRunning()
		})
	}
	queued := func(body string) string {
		var text string
		eventually(t, body, func() bool {
			for _, q := range f.queue() {
				if q.Thread == thread && strings.Contains(q.Text, body) {
					text = q.Text
				}
			}
			return text != ""
		})
		return text
	}
	drop()
	cli.mustCall("owner_send", protocol.OwnerSendRequest{To: id, Body: "from owner"})
	queued("from owner")
	drop()
	m := protocol.Message{ID: "m_test_bot", To: id, From: "s_test_bot", FromHarness: "bot", FromName: "test bot", Body: "from bot"}
	if result := n.d.deliverTo(context.Background(), &localSession{info: protocol.SessionInfo{Harness: "cto"}}, m); !result.Delivered {
		t.Fatalf("bot delivery: %+v", result)
	}
	if text := queued("from bot"); !strings.Contains(text, "peer input") {
		t.Fatalf("bot text missing peer framing: %s", text)
	}
	lines := logs.String()
	if strings.Count(lines, "cto.wake trigger=bot harness=codex") != 1 || strings.Count(lines, "cto.wake trigger=owner harness=codex") != 2 {
		t.Fatalf("wakes: %s", lines)
	}
}
