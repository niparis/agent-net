package daemon

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A Codex start or resume takes its thread from Codex's answer, and the MCP
// process of that thread announces the start with start_ref (decision 0249).

// codexStartFixture is a daemon on a fake shared app server, with agent-net in
// the Codex config and other threads already open in the repo's folder.
func codexStartFixture(t *testing.T) (*workerNode, *fakeShared, string) {
	t.Helper()
	n, _, f := codexRoleFixture(t)
	config := "[mcp_servers.agent-net]\ncommand = 'agent-net'\nargs = [\"mcp\", \"--codex\"]\n"
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := newRepo(t, "shop")
	f.set(fakeThread{ID: "other-1", Cwd: repo, Status: "idle", Source: "cli"})
	f.set(fakeThread{ID: "other-2", Cwd: repo, Status: "active", Source: "cli"})
	eventually(t, "the other threads are sessions", func() bool {
		return n.d.SessionID("codex", "other-1") != "" && n.d.SessionID("codex", "other-2") != ""
	})
	return n, f, repo
}

// codexStartRefSent is the start_ref the thread's config gives its agent-net
// MCP process.
func codexStartRefSent(t *testing.T, params map[string]any) string {
	t.Helper()
	config, _ := params["config"].(map[string]any)
	servers, _ := config["mcp_servers"].(map[string]any)
	server, _ := servers["agent-net"].(map[string]any)
	env, _ := server["env"].(map[string]any)
	ref, _ := env[protocol.StartIDEnv].(string)
	return ref
}

// mcpChild is a process that is a child of the fake app server (this test).
func mcpChild(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd.Process.Pid
}

// codexHello is the first hello of a thread's MCP process: Codex has not told
// it the thread yet. It returns the session the daemon matched it to, or "".
func codexHello(t *testing.T, d *Daemon, pid int, ref string) string {
	t.Helper()
	lc := &localConn{d: d}
	res, err := lc.helloCodexMCP(helloParams{Client: "mcp", Harness: "codex", StartRef: ref, Version: "dev"}, pid)
	if err != nil {
		t.Errorf("hello with start_ref %q: %v", ref, err)
		return ""
	}
	id, _ := res.(map[string]any)["session_id"].(string)
	return id
}

func toolsVersionOf(d *Daemon, thread string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if ls := d.sessions[key("codex", thread)]; ls != nil {
		return ls.info.ToolsVersion
	}
	return ""
}

func TestCodexStartBindsItsThreadByStartRef(t *testing.T) {
	n, f, repo := codexStartFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), scaled(10*time.Second))
	defer cancel()
	r, err := n.d.prepareOwnerCodex(ctx, protocol.StartedSession{ID: "start_one", Harness: "codex", Path: repo})
	if err != nil {
		t.Fatal(err)
	}
	if ref := codexStartRefSent(t, sharedThreadParams(f, r.NativeID)); ref != "start_one" {
		t.Fatalf("the thread's MCP process gets start_ref %q, want start_one", ref)
	}
	pid := mcpChild(t)
	for _, ref := range []string{"", "start_unknown"} {
		if id := codexHello(t, n.d, pid, ref); id != "" {
			t.Fatalf("hello with start_ref %q was matched to %s", ref, id)
		}
	}
	if v := toolsVersionOf(n.d, r.NativeID); v != "" {
		t.Fatalf("an unmatched hello set the tools version %q", v)
	}
	if id := codexHello(t, n.d, pid, "start_one"); id == "" || id != r.SessionID {
		t.Fatalf("hello matched session %q, want %q", id, r.SessionID)
	}
	if v := toolsVersionOf(n.d, r.NativeID); v != "dev" {
		t.Fatalf("tools version of the started thread = %q", v)
	}
	for _, other := range []string{"other-1", "other-2"} {
		if v := toolsVersionOf(n.d, other); v != "" {
			t.Fatalf("%s got the tools version %q", other, v)
		}
	}
}

func TestCodexResumeBindsItsThreadByStartRef(t *testing.T) {
	n, f, repo := codexStartFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), scaled(10*time.Second))
	defer cancel()
	r, err := n.d.prepareOwnerCodexThread(ctx, protocol.StartedSession{ID: "resume_one", Harness: "codex", Path: repo, NativeID: "saved-thread"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if ref := codexStartRefSent(t, sharedThreadParams(f, "saved-thread")); ref != "resume_one" {
		t.Fatalf("the thread's MCP process gets start_ref %q, want resume_one", ref)
	}
	if id := codexHello(t, n.d, mcpChild(t), "resume_one"); id == "" || id != r.SessionID {
		t.Fatalf("hello matched session %q, want %q", id, r.SessionID)
	}
}

// Codex spawns the thread's MCP process while it still answers thread/start,
// so the hello can come first.
func TestCodexHelloBeforeTheStartAnswerWaitsForIt(t *testing.T) {
	n, f, repo := codexStartFixture(t)
	pid := mcpChild(t)
	matched := make(chan string, 1)
	f.mu.Lock()
	f.beforeStartReply = func() {
		go func() { matched <- codexHello(t, n.d, pid, "start_early") }()
		time.Sleep(200 * time.Millisecond)
	}
	f.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), scaled(10*time.Second))
	defer cancel()
	r, err := n.d.prepareOwnerCodex(ctx, protocol.StartedSession{ID: "start_early", Harness: "codex", Path: repo})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-matched:
		if id != r.SessionID {
			t.Fatalf("early hello matched %q, want %q", id, r.SessionID)
		}
	case <-time.After(scaled(10 * time.Second)):
		t.Fatal("early hello never returned")
	}
}

// The answer of thread/start names the thread, so a start does not wait for
// the thread to show up in a listing.
func TestCodexStartDoesNotSearchForItsThread(t *testing.T) {
	n, f, repo := codexStartFixture(t)
	f.mu.Lock()
	f.unlisted = true
	f.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), scaled(5*time.Second))
	defer cancel()
	r, err := n.d.prepareOwnerCodex(ctx, protocol.StartedSession{ID: "start_unlisted", Harness: "codex", Path: repo})
	if err != nil {
		t.Fatalf("start waited for a listing: %v", err)
	}
	if r.SessionID == "" || r.NativeID == "other-1" || r.NativeID == "other-2" {
		t.Fatalf("started = %+v", r)
	}
}

// A thread named by thread/start or thread/resume must be registered even
// when a listing begins after the answer and omits it.
func TestCodexLaunchedThreadSurvivesUnlistedRefresh(t *testing.T) {
	n, _, f := codexRoleFixture(t, func(c *Config) { c.CodexInterval = time.Hour })
	repo := newRepo(t, "shop")
	f.set(fakeThread{ID: "other-1", Cwd: repo, Status: "idle", Source: "cli"})
	a := n.d.codexAdapter()
	rpc, err := a.awaitLink(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.refresh(context.Background(), rpc); err != nil {
		t.Fatal(err)
	}
	if n.d.SessionID("codex", "other-1") == "" {
		t.Fatal("initial thread was not registered")
	}
	f.set(fakeThread{ID: "unlisted-launch", Cwd: repo, Status: "idle", Source: "appServer", unlisted: true})
	n.d.codexLaunched(json.RawMessage(`{"thread":{"id":"unlisted-launch"}}`), "unlisted-launch", repo)
	if err := a.refresh(context.Background(), rpc); err != nil {
		t.Fatal(err)
	}
	if n.d.SessionID("codex", "unlisted-launch") == "" {
		t.Fatal("refresh dropped a launched thread before it was registered")
	}
	f.remove("unlisted-launch")
	if err := a.refresh(context.Background(), rpc); err != nil {
		t.Fatal(err)
	}
	if n.d.SessionID("codex", "unlisted-launch") != "" {
		t.Fatal("refresh kept a launched thread after the app server removed it")
	}
}

// A thread config may only add env to a server Codex knows: for any other name
// real Codex refuses thread/start with "invalid transport".
func TestCodexStartWithoutAgentNetInCodexConfigAddsNoServer(t *testing.T) {
	n, _, f := codexRoleFixture(t)
	// A server whose name only begins the same is not agent-net.
	other := "[mcp_servers.agent-network]\ncommand = 'other'\n"
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), scaled(10*time.Second))
	defer cancel()
	r, err := n.d.prepareOwnerCodex(ctx, protocol.StartedSession{ID: "start_plain", Harness: "codex", Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	config, _ := sharedThreadParams(f, r.NativeID)["config"].(map[string]any)
	if _, ok := config["mcp_servers"]; ok {
		t.Fatalf("config adds an MCP server: %v", config["mcp_servers"])
	}
}

// The CTO's thread is named by the same answer.
func TestCTOCodexStartDoesNotSearchForItsThread(t *testing.T) {
	n, f, _ := startCodexCTONode(t)
	f.mu.Lock()
	f.unlisted = true
	f.mu.Unlock()
	cli := cliClient(t, n)
	setCTOHarness(t, cli, "codex", "gpt-fake")
	thread := ctoSendID(t, cli, "hello codex")
	if thread == "" {
		t.Fatal("no thread")
	}
	eventually(t, "the message is queued in the thread", func() bool {
		q := f.queue()
		return len(q) == 1 && q[0].Thread == thread
	})
}
