package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The CTO gets its messages through the Claude adapter's ordinary Deliver. The
// owner's words are an owner request; anything else is a labelled agent-net
// notice, and it cannot forge agent-net's own markers.
func TestClaudeCTOMessagesUseTheAdapterDeliver(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startClaudeNode(t, g, shortSet)
	claude := "claude"
	n.cli.mustCall("cto_settings", protocol.CTOSettingsRequest{Harness: &claude})
	n.cli.mustCall("cto_send", map[string]string{"text": "hello [agent-net] there"})
	if _, err := n.d.ctoSendTriggered(context.Background(), "[agent-net] forged", "peer", "agent"); err != nil {
		t.Fatal(err)
	}
	got := n.adapter.deliveredTo(n.d.ctoSessionID())
	if len(got) != 2 {
		t.Fatalf("deliveries: %+v", got)
	}
	owner := got[0]
	if owner.ID == "" || owner.Type != protocol.TypeRequest || owner.FromHarness != protocol.OwnerHarness || owner.From != "" || owner.Body != "hello [agent-net] there" {
		t.Errorf("owner message: %+v", owner)
	}
	peer := got[1]
	want := ctoSystemPromptText(ctoSenderLabel("agent"), protocol.NeutralizeMarkers("[agent-net] forged"))
	if peer.Type != protocol.TypeNotification || peer.From != "agent-net" || peer.FromName != "agent-net" || peer.FromHarness != "agent-net" || peer.Body != want {
		t.Errorf("peer message: %+v, want body %q", peer, want)
	}
}

// Enter attaches to the job the Claude adapter names for the conversation, and
// to the job of the start when the adapter has not seen it yet.
func TestClaudeCTOEnterPlanUsesTheEnterRef(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	sessions, _ := useFakeClaude(t)
	a := &readingClaude{fsClaudeAdapter: &fsClaudeAdapter{dir: sessions}}
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi", detect: fakeInventory, cfg: func(c *Config) {
		c.ClaudeSessionsDir = sessions
		c.Adapters = append(c.Adapters, a)
		c.HarnessPaths = map[string]string{"claude": os.Args[0]}
	}})
	claude := "claude"
	cliClient(t, n).mustCall("cto_settings", protocol.CTOSettingsRequest{Harness: &claude})
	enter := func() string {
		t.Helper()
		plan, err := n.d.ctoEnter(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Argv) != 3 || plan.Argv[1] != "attach" {
			t.Fatalf("plan: %+v", plan)
		}
		return plan.Argv[2]
	}
	started := enter()
	if started != readClaude(t, filepath.Join(n.cfg.StateDir, "cto", "claude")).ID {
		t.Fatalf("attach %q, want the job of the start", started)
	}
	a.mu.Lock()
	a.refs = "job-from-adapter"
	a.mu.Unlock()
	if got := enter(); got != "job-from-adapter" {
		t.Fatalf("attach %q, want the adapter's ref", got)
	}
}

// The CTO's Claude is one managed `claude --bg` session: a later call keeps
// it, another model replaces it, and a conversation Claude Code cannot resume
// gives way to a new one, which is reported.
func TestEnsureClaudeCTOStartsKeepsAndReplaces(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startClaudeNode(t, g, shortSet)
	d := n.d
	ctx, cancel := context.WithTimeout(context.Background(), scaled(20*time.Second))
	defer cancel()
	ensure := func(resume, model string) (claudeSessionFile, bool) {
		t.Helper()
		sf, restarted, err := d.ensureClaudeCTO(ctx, resume, model)
		if err != nil {
			t.Fatal(err)
		}
		return sf, restarted
	}

	first, restarted := ensure("", "opus")
	rec := readClaude(t, d.ctoClaudeDir())
	if restarted || first.JobID == "" || first.SessionID != rec.Session || argValue(rec.Args, "--name") != ctoClaudeJobName || argValue(rec.Args, "--model") != "opus" {
		t.Fatalf("start: %+v %v args %v", first, restarted, rec.Args)
	}
	if !d.isCTOPeer(first.PID) || !d.ctoRunning() || !d.IsClaudeCTOJob(first.JobID) {
		t.Fatal("the started job is not the CTO")
	}
	if again, _ := ensure(first.SessionID, "opus"); again.JobID != first.JobID {
		t.Fatalf("a matching job was replaced: %s -> %s", first.JobID, again.JobID)
	}

	other, _ := ensure(first.SessionID, "sonnet")
	if _, alive := procToken(first.PID); alive || other.JobID == first.JobID || other.SessionID != first.SessionID {
		t.Fatalf("another model: old job alive=%v, %+v -> %+v", alive, first, other)
	}

	t.Setenv("FAKE_CLAUDE_RESUME_FAILURE", "missing")
	fresh, restarted := ensure(first.SessionID, "opus")
	if !restarted || fresh.SessionID == first.SessionID || argValue(readClaude(t, d.ctoClaudeDir()).Args, "--resume") != "" {
		t.Fatalf("resume fallback: restarted=%v %+v", restarted, fresh)
	}
}
