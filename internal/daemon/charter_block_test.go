package daemon

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A Claude Code session keeps every hook answer in its transcript, so the
// full charter block is sent once per session. Later prompts get nothing,
// a change sends the full new text, and a compaction sends it again because
// the summary may have dropped it.

const charterBlockNativeID = "claude-block"

// claudeCharterSession makes a Claude Code session in a repo named demo and
// returns the node and a command-line connection that asks the way the hook
// does. The repo has a charter, so every answer would carry it on main.
func claudeCharterSession(t *testing.T) (*testGateway, *node, *localClient, string) {
	t.Helper()
	g := startGateway(t, t.TempDir(), "")
	sessDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(sessDir, "1.json"), []byte(`{"pid":1,"sessionId":"`+charterBlockNativeID+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	adapter := &fakeAdapter{harness: "claude"}
	n := startNode(t, g, nodeOpts{adapter: adapter, claudeDir: sessDir, cmdline: "/usr/bin/pi"})
	repo := newRepo(t, "demo")
	adapter.setSessions(protocol.SessionInfo{Harness: "claude", NativeID: charterBlockNativeID, Cwd: repo, Status: "idle"})
	eventually(t, "Claude session registered", func() bool {
		return adapter.host.SessionID("claude", charterBlockNativeID) != ""
	})
	if err := g.gw.Store().SetCharter("demo", "purpose", "First purpose.", "owner"); err != nil {
		t.Fatal(err)
	}
	return g, n, cliClient(t, n), charterBlockNativeID
}

func claudePrompt(t *testing.T, cli *localClient, nativeID, prompt string) protocol.PolicyResult {
	t.Helper()
	return askPolicy(t, cli, protocol.PolicyRequest{Harness: "claude", NativeID: nativeID, Prompt: prompt})
}

func TestClaudeCharterBlockOncePerSession(t *testing.T) {
	t.Parallel()
	_, _, cli, nativeID := claudeCharterSession(t)
	for turn := 1; turn <= 3; turn++ {
		got := claudePrompt(t, cli, nativeID, "turn "+string(rune('0'+turn)))
		has := strings.Contains(got.Charter, "First purpose.")
		if turn == 1 && !has {
			t.Fatalf("the first prompt has no charter block:\n%s", got.Charter)
		}
		if turn > 1 && has {
			t.Fatalf("prompt %d repeated the charter block:\n%s", turn, got.Charter)
		}
	}
}

func TestClaudeCharterBlockAgainAfterChange(t *testing.T) {
	t.Parallel()
	g, n, cli, nativeID := claudeCharterSession(t)
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	n.d.policy.now = func() time.Time { return now }
	if got := claudePrompt(t, cli, nativeID, "first"); !strings.Contains(got.Charter, "First purpose.") {
		t.Fatalf("the first prompt has no charter block:\n%s", got.Charter)
	}
	if err := g.gw.Store().SetCharter("demo", "purpose", "Second purpose.", "owner"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	changed := claudePrompt(t, cli, nativeID, "second")
	if !strings.Contains(changed.Charter, protocol.CharterChangedNotice) {
		t.Fatalf("the changed charter has no change line:\n%s", changed.Charter)
	}
	if !strings.Contains(changed.Charter, "Second purpose.") {
		t.Fatalf("the changed charter block is not the new text:\n%s", changed.Charter)
	}
	if again := claudePrompt(t, cli, nativeID, "third"); strings.Contains(again.Charter, "purpose:") {
		t.Fatalf("the unchanged charter was sent again:\n%s", again.Charter)
	}
}

func TestClaudeCharterBlockAgainAfterCompaction(t *testing.T) {
	t.Parallel()
	_, _, cli, nativeID := claudeCharterSession(t)
	if got := claudePrompt(t, cli, nativeID, "first"); !strings.Contains(got.Charter, "First purpose.") {
		t.Fatalf("the first prompt has no charter block:\n%s", got.Charter)
	}
	if got := claudePrompt(t, cli, nativeID, "second"); got.Charter != "" {
		t.Fatalf("the second prompt repeated the charter block:\n%s", got.Charter)
	}
	cli.mustCall(protocol.MethodCompaction, protocol.CompactionRequest{Harness: "claude", NativeID: nativeID})
	if got := claudePrompt(t, cli, nativeID, "third"); !strings.Contains(got.Charter, "First purpose.") {
		t.Fatalf("the prompt after a compaction has no charter block:\n%s", got.Charter)
	}
	if got := claudePrompt(t, cli, nativeID, "fourth"); got.Charter != "" {
		t.Fatalf("the block was repeated after the compaction send:\n%s", got.Charter)
	}
}

// The send state is kept in daemon.db, so a daemon restart (one per release)
// does not send an unchanged block again. A change and a compaction still do.
func TestClaudeCharterBlockSurvivesDaemonRestart(t *testing.T) {
	t.Parallel()
	g, n, cli, nativeID := claudeCharterSession(t)
	if got := claudePrompt(t, cli, nativeID, "first"); !strings.Contains(got.Charter, "First purpose.") {
		t.Fatalf("the first prompt has no charter block:\n%s", got.Charter)
	}
	restartClaude(t, n, nativeID)
	cli = cliClient(t, n)
	if got := claudePrompt(t, cli, nativeID, "after restart"); strings.Contains(got.Charter, "purpose:") {
		t.Fatalf("the unchanged block was sent again after a restart:\n%s", got.Charter)
	}
	if err := g.gw.Store().SetCharter("demo", "purpose", "Second purpose.", "owner"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(time.Hour)
	n.d.policy.now = func() time.Time { return now }
	got := claudePrompt(t, cli, nativeID, "after change")
	if !strings.Contains(got.Charter, "Second purpose.") || !strings.Contains(got.Charter, protocol.CharterChangedNotice) {
		t.Fatalf("the changed block was not sent after a restart:\n%s", got.Charter)
	}
	restartClaude(t, n, nativeID)
	cli = cliClient(t, n)
	cli.mustCall(protocol.MethodCompaction, protocol.CompactionRequest{Harness: "claude", NativeID: nativeID})
	restartClaude(t, n, nativeID)
	cli = cliClient(t, n)
	if got := claudePrompt(t, cli, nativeID, "after compaction and restart"); !strings.Contains(got.Charter, "Second purpose.") {
		t.Fatalf("a compaction before a restart did not send the block again:\n%s", got.Charter)
	}
}

// restartClaude restarts the daemon, shows the fake adapter's Claude session to
// the new daemon again and waits until the gateway has it, so a prompt gets
// its full context.
func restartClaude(t *testing.T, n *node, nativeID string) {
	t.Helper()
	n.d.mu.Lock()
	info := n.d.sessions[key("claude", nativeID)].info
	n.d.mu.Unlock()
	n.restart()
	n.adapter.setSessions(info)
	eventually(t, "Claude session registered again", func() bool {
		return n.adapter.host.SessionID("claude", nativeID) != ""
	})
}

// A daemon.db from before the notes hash shared the charter row upgrades in
// place: the old charter hash stays and the notes hash starts empty.
func TestCharterSentRowUpgradesWithNotesHash(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "daemon.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE charter_sent (session_id TEXT PRIMARY KEY, hash TEXT NOT NULL);
INSERT INTO charter_sent VALUES('s_old', 'old-hash')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	st, err := openState(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	sent, err := st.charterSents()
	if err != nil || len(sent) != 1 || sent["s_old"].charter != "old-hash" || sent["s_old"].notes != "" {
		t.Fatalf("old row after upgrade: %+v %v", sent, err)
	}
}

func TestMergerBriefRestoredAfterCompaction(t *testing.T) {
	g, n, cli, nativeID := claudeCharterSession(t)
	assignCharterMerger(t, g, n, nativeID)
	sid := n.adapter.host.SessionID("claude", nativeID)
	first := claudePrompt(t, cli, nativeID, "first").Charter
	if !strings.Contains(first, protocol.MergerBrief) {
		t.Fatalf("missing merger brief: %s", first)
	}
	t.Logf("step: open merger turn; frame: %s", first)
	// Seed the previous release's brief to exercise an upgrade's persisted hash.
	n.d.charterSends.take(sid, strings.Replace(first, "Choose the narrowest test scope the diff needs.", "Choose tests.", 1))
	changed := claudePrompt(t, cli, nativeID, "upgrade").Charter
	if !strings.Contains(changed, protocol.MergerBrief) {
		t.Fatalf("missing updated brief: %s", changed)
	}
	t.Logf("step: upgrade brief; frame: %s", changed)
	if got := claudePrompt(t, cli, nativeID, "unchanged").Charter; got != "" {
		t.Fatalf("repeated brief: %s", got)
	}
	cli.mustCall(protocol.MethodCompaction, protocol.CompactionRequest{Harness: "claude", NativeID: nativeID})
	if got := claudePrompt(t, cli, nativeID, "compacted").Charter; !strings.Contains(got, protocol.MergerBrief) {
		t.Fatalf("missing restored brief: %s", got)
	} else {
		t.Logf("step: compact merger; frame: %s", got)
	}
}

func TestExternallyStartedMergerGetsBriefAfterDaemonRestart(t *testing.T) {
	g, n, cli, nativeID := claudeCharterSession(t)
	if got := claudePrompt(t, cli, nativeID, "ordinary session").Charter; strings.Contains(got, protocol.MergerBrief) {
		t.Fatal("ordinary session received merger brief")
	}
	// Discovery and assignment bypass merger_start, just as a hand-started session does.
	assignCharterMerger(t, g, n, nativeID)
	restartClaude(t, n, nativeID)
	cli = cliClient(t, n)
	got := claudePrompt(t, cli, nativeID, "reused merger").Charter
	if !strings.Contains(got, protocol.MergerBrief) || !strings.Contains(got, protocol.CharterChangedNotice) {
		t.Fatalf("reused external merger did not get its changed charter: %s", got)
	}
	t.Logf("step: reuse hand-started merger after daemon restart; frame: %s", got)
}

func assignCharterMerger(t *testing.T, g *testGateway, n *node, nativeID string) {
	t.Helper()
	sid := n.adapter.host.SessionID("claude", nativeID)
	if err := g.gw.Store().SetMerger(protocol.MergerSetRequest{Project: "demo", NodeID: n.d.cfg.NodeID, SessionID: sid}, "owner"); err != nil {
		t.Fatal(err)
	}
}
