package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

type ctoWaitingContext struct {
	context.Context
	observed chan struct{}
	once     sync.Once
}

func (c *ctoWaitingContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.observed) })
	return c.Context.Done()
}

func TestCTOResumeCopy(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	t.Setenv("FAKE_CLAUDE_NEW_RESUME_ID", "1")
	g := startGateway(t, t.TempDir(), "")
	n := startClaudeNode(t, g, shortSet)
	harness := "claude"
	n.cli.mustCall("cto_settings", protocol.CTOSettingsRequest{Harness: &harness})
	old := "old-conversation"
	if err := n.d.setCTOConversation("claude", old); err != nil {
		t.Fatal(err)
	}
	if _, err := n.d.st.db.Exec(`INSERT INTO cto_actions(session_id,harness,text,at) VALUES(?,'claude','saved action',1)`, old); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := n.d.ctoEnter(ctx); err != nil {
		t.Fatal(err)
	}
	id, err := n.d.claudeCTOSession()
	if err != nil || id == "" || id == old {
		t.Fatalf("session %q: %v", id, err)
	}
	var actionID string
	if err := n.d.st.db.QueryRow(`SELECT session_id FROM cto_actions WHERE text='saved action'`).Scan(&actionID); err != nil || actionID != id {
		t.Fatalf("action session %q, want %q: %v", actionID, id, err)
	}
}

func TestCTOAdoptRunningBackground(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startClaudeNode(t, g, shortSet)
	harness := "claude"
	n.cli.mustCall("cto_settings", protocol.CTOSettingsRequest{Harness: &harness})
	first, err := n.d.ctoEnter(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	n.d.cto.mu.Lock()
	n.d.releaseClaudeCTOLocked()
	n.d.cto.mu.Unlock()
	second, err := n.d.ctoEnter(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first.Argv[2] != second.Argv[2] {
		t.Fatalf("started another job: %v -> %v", first.Argv, second.Argv)
	}
}

func TestCTOStartingOperatorReadsAndConcurrentEnter(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startClaudeNode(t, g, shortSet)
	harness := "claude"
	n.cli.mustCall("cto_settings", protocol.CTOSettingsRequest{Harness: &harness})
	dir := t.TempDir()
	bin, calls, release := filepath.Join(dir, "claude"), filepath.Join(dir, "calls"), filepath.Join(dir, "release")
	// Pause only --bg; capability queries and stop still use the fake harness.
	script := "#!/bin/sh\nif [ \"$1\" = --bg ]; then\n echo start >> '" + calls + "'\n while [ ! -f '" + release + "' ]; do sleep 0.01; done\nfi\nexec '" + os.Args[0] + "' \"$@\"\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	n.d.cfg.HarnessPaths["claude"] = bin
	// Exercise the real owner process check; the harness normally bypasses it.
	n.d.inSession = func(int) bool { return n.d.insideSession(99999999) }
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	defer os.WriteFile(release, nil, 0600)
	done := make(chan error, 2)
	go func() { _, err := n.d.ctoEnter(ctx); done <- err }()
	eventually(t, "start entered", func() bool { _, err := os.Stat(calls); return err == nil })
	waiting := &ctoWaitingContext{Context: ctx, observed: make(chan struct{})}
	go func() { _, err := n.d.ctoEnter(waiting); done <- err }()
	select {
	case <-waiting.observed:
	case <-time.After(time.Second):
		t.Fatal("second enter did not wait for start")
	}
	short, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer stop()
	canceled := make(chan error, 1)
	go func() { _, err := n.d.ctoEnter(short); canceled <- err }()
	select {
	case err := <-canceled:
		if err == nil {
			t.Error("canceled enter succeeded")
		}
	case <-time.After(time.Second):
		t.Error("second enter ignored its context")
	}
	for _, method := range []string{"graph_get", "cto_settings", "usage", "notification_settings"} {
		result := make(chan error, 1)
		go func() { _, err := n.cli.call(method, json.RawMessage(`{}`)); result <- err }()
		select {
		case err := <-result:
			if err != nil {
				t.Errorf("%s: %v", method, err)
			}
		case <-time.After(time.Second):
			t.Errorf("%s blocked behind Claude start", method)
		}
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	raw, err := os.ReadFile(calls)
	if err != nil || strings.Count(string(raw), "start") != 1 {
		t.Fatalf("starts %q: %v", raw, err)
	}
}

func TestCTOClaudeFailedResumeFallback(t *testing.T) {
	for _, mode := range []string{"missing", "crash", "cli-missing"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
			t.Setenv("FAKE_CLAUDE_RESUME_FAILURE", mode)
			g := startGateway(t, t.TempDir(), "")
			n := startClaudeNode(t, g, shortSet)
			harness := "claude"
			n.cli.mustCall("cto_settings", protocol.CTOSettingsRequest{Harness: &harness})
			// A CTO that has not started has no folder: the start writes its
			// skill, not a settings read or a wake.
			skill, _ := ctoSkillDir(n.cfg.StateDir, "claude")
			if _, err := os.Stat(skill); !os.IsNotExist(err) {
				t.Fatalf("skill written before the start: %v", err)
			}
			old := "missing-session"
			if err := n.d.setCTOConversation("claude", old); err != nil {
				t.Fatal(err)
			}
			if _, err := n.d.st.db.Exec(`INSERT INTO cto_actions(session_id,harness,text,at) VALUES(?,'claude','preserved action',1)`, old); err != nil {
				t.Fatal(err)
			}
			plan, err := n.d.ctoEnter(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(plan.Note, "The CTO's Claude conversation was closed by Claude Code; started a new one.") {
				t.Fatalf("notice: %q", plan.Note)
			}
			id, err := n.d.claudeCTOSession()
			if err != nil || id == "" || id == old || id == "failed-copy" {
				t.Fatalf("stored id %q: %v", id, err)
			}
			var actionID string
			if err := n.d.st.db.QueryRow(`SELECT session_id FROM cto_actions WHERE text='preserved action'`).Scan(&actionID); err != nil || actionID != id {
				t.Fatalf("action session %q, want %q: %v", actionID, id, err)
			}
			rec := readClaude(t, filepath.Join(n.cfg.StateDir, "cto", "claude"))
			if argValue(rec.Args, "--resume") != "" {
				t.Fatalf("fallback resumed: %v", rec.Args)
			}
			if _, err := os.Stat(filepath.Join(skill, "SKILL.md")); err != nil {
				t.Fatalf("CTO skill after the start: %v", err)
			}
			stopClaudeCTO(n.d)
			t.Setenv("FAKE_CLAUDE_RESUME_FAILURE", "")
			if _, err := n.d.ctoEnter(context.Background()); err != nil {
				t.Fatal(err)
			}
			rec = readClaude(t, filepath.Join(n.cfg.StateDir, "cto", "claude"))
			if got := argValue(rec.Args, "--resume"); got != id {
				t.Fatalf("next resume %q, want %q", got, id)
			}
		})
	}
}

func TestCTOClaudeOtherStartupFailureKeepsSession(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	t.Setenv("FAKE_CLAUDE_RESUME_FAILURE", "other")
	g := startGateway(t, t.TempDir(), "")
	n := startClaudeNode(t, g, shortSet)
	harness := "claude"
	n.cli.mustCall("cto_settings", protocol.CTOSettingsRequest{Harness: &harness})
	if err := n.d.setCTOConversation("claude", "prior-session"); err != nil {
		t.Fatal(err)
	}
	_, err := n.d.ctoEnter(context.Background())
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("error: %v", err)
	}
	id, err := n.d.claudeCTOSession()
	if err != nil || id != "prior-session" {
		t.Fatalf("stored id %q: %v", id, err)
	}
}

// Claude Code writes its background job state as {"state": ..., "detail": ...}.
// v0.4.52 read "status" and never saw a live job, so every CTO start ran
// into its deadline. Any state that does not mean the job ended counts as
// alive; the process check decides then.
func TestClaudeCTOJobStateReadsClaudesKeys(t *testing.T) {
	dir := t.TempDir()
	sessions := filepath.Join(dir, "sessions")
	write := func(ref, body string) {
		job := filepath.Join(dir, "jobs", ref)
		if err := os.MkdirAll(job, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(job, "state.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("live", `{"state":"working","detail":null,"sessionId":"x"}`)
	write("gone", `{"state":"failed","detail":"source session 48072c8a not found"}`)
	write("old", `{"status":"crashed","error":"boom"}`)
	if state, _ := claudeBgJobState(sessions, "live"); state != "working" || claudeJobEnded(state) {
		t.Fatalf("live job: state %q, ended %v", state, claudeJobEnded(state))
	}
	state, detail := claudeBgJobState(sessions, "gone")
	if !claudeJobEnded(state) || !strings.Contains(detail, "not found") {
		t.Fatalf("failed job: state %q detail %q", state, detail)
	}
	if state, _ := claudeBgJobState(sessions, "old"); state != "crashed" {
		t.Fatalf("older keys: state %q", state)
	}
}

// A daemon restart (every auto-upgrade) must not end the CTO's Claude job:
// that lost the owner's CTO conversation. Releasing forgets the job; the
// process keeps running so the next daemon can adopt it.
func TestReleasingTheClaudeCTOLeavesItsJobRunning(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	d := &Daemon{}
	d.claudeCTOPID, d.claudeCTOJobID = cmd.Process.Pid, "job-1"
	d.setClaudeCTONative("s-1")
	d.releaseClaudeCTOLocked()
	if _, alive := procToken(cmd.Process.Pid); !alive {
		t.Fatal("releasing the CTO ended its Claude job")
	}
	if d.claudeCTOJobID != "" || d.claudeCTOPID != 0 || d.claudeCTONative() != "" {
		t.Fatal("the daemon still holds the released job")
	}
}

func TestCTOClaudeIdleDoneJobRemainsAvailable(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startClaudeNode(t, g, shortSet)
	harness := "claude"
	n.cli.mustCall("cto_settings", protocol.CTOSettingsRequest{Harness: &harness})
	first, err := n.d.ctoEnter(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	n.d.cto.mu.Lock()
	ref, pid := n.d.claudeCTOJobID, n.d.claudeCTOPID
	n.d.cto.mu.Unlock()
	job := filepath.Join(filepath.Dir(n.d.cfg.ClaudeSessionsDir), "jobs", ref)
	if err := os.MkdirAll(job, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(job, "state.json"), []byte(`{"state":"done","tempo":"idle"}`), 0600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "discovery to list the idle job", n.d.ctoRunning)
	second, err := n.d.ctoEnter(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first.Argv[2] != second.Argv[2] {
		t.Fatalf("started another job: %v -> %v", first.Argv, second.Argv)
	}
	if _, err := n.d.ctoSendTriggered(context.Background(), "hello", "owner", "owner"); err != nil {
		t.Fatal(err)
	}
	n.d.cto.mu.Lock()
	if n.d.claudeCTOJobID != ref {
		t.Errorf("message started another job: %s -> %s", ref, n.d.claudeCTOJobID)
	}
	n.d.cto.mu.Unlock()
	p, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Kill(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the dead job to leave the CTO dormant", func() bool { return !n.d.ctoRunning() })
}

// A daemon start reads the CTO's conversation from session_conversations, the
// table every turn writes, not from the cto columns the old migration copied
// once. A database last used by a build that still wrote those columns resumes
// the conversation it was in.
func TestCTOConversationComesFromSessionConversations(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	stateDir := t.TempDir()
	st, err := openState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	// The old build made no such table, so the test makes it to prove what the
	// new build reads, not only that it creates the table.
	if _, err := st.db.Exec(`CREATE TABLE IF NOT EXISTS session_conversations (
 session_id TEXT NOT NULL, harness TEXT NOT NULL, native_id TEXT NOT NULL DEFAULT '',
 updated_at INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(session_id, harness))`); err != nil {
		t.Fatal(err)
	}
	const ctoID = "s_cto_conversation"
	if _, err := st.db.Exec(`INSERT INTO session_conversations(session_id,harness,native_id,updated_at) VALUES(?,'claude','from-session-conversations',1)`, ctoID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO cto_network(id,session_id) VALUES(1,?) ON CONFLICT(id) DO UPDATE SET session_id=excluded.session_id`, ctoID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`UPDATE cto SET claude_session_id='from-the-old-column' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if err := st.db.Close(); err != nil {
		t.Fatal(err)
	}

	g := startGateway(t, t.TempDir(), "")
	n := startClaudeNodeWith(t, g, shortSet, func(c *Config) { c.StateDir = stateDir })
	got, err := n.d.claudeCTOSession()
	if err != nil {
		t.Fatal(err)
	}
	if got != "from-session-conversations" {
		t.Fatalf("the Claude CTO resumes %q, want the conversation in session_conversations", got)
	}
}

// Every Claude hook asks whether its session is the CTO's conversation, so the
// answer comes from memory: at start, and after each change of the stored one.
func TestClaudeCTOHookCheckDoesNotWaitForTheStore(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	stateDir := t.TempDir()
	st, err := openState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO session_conversations(session_id,harness,native_id,updated_at) VALUES(?,'claude','kept',1)`, ctoConversationSession); err != nil {
		t.Fatal(err)
	}
	if err := st.db.Close(); err != nil {
		t.Fatal(err)
	}
	g := startGateway(t, t.TempDir(), "")
	n := startClaudeNodeWith(t, g, shortSet, func(c *Config) { c.StateDir = stateDir })

	check := func(when, want string) {
		t.Helper()
		release := holdStore(t, n.d.st)
		defer release()
		answersWhileHeld(t, when, release, func() error {
			for _, native := range []string{"kept", "next", "another"} {
				if got := n.d.isClaudeCTONative(native); got != (native == want) {
					return fmt.Errorf("%s: %q is the CTO's: %v", when, native, got)
				}
			}
			return nil
		})
	}
	check("after a daemon start", "kept")
	if err := n.d.saveClaudeCTOSession("kept", "next"); err != nil {
		t.Fatal(err)
	}
	check("after a resume changed the conversation", "next")
	if err := n.d.resetClaudeCTO(0); err != nil {
		t.Fatal(err)
	}
	check("after a new conversation", "")
}
