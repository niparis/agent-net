package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// Claude Code ends the process of an idle background session and removes its
// session file. While its lead is online the session comes back on the same
// conversation, with nobody asking and no message queued.
func TestLostClaudeSessionIsResumedWhileItsLeadIsOnline(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	repo := newRepo(t, "shop")
	listing := filepath.Join(t.TempDir(), "agents.json")
	t.Setenv("FAKE_CLAUDE_AGENTS_FILE", listing)
	t.Setenv("FAKE_CLAUDE_AGENTS_LOG", filepath.Join(t.TempDir(), "calls"))

	// The first session of a Repo leads it; the next one is its member.
	store := g.gw.Store()
	if _, err := store.UpsertSession(c.d.NodeID(), protocol.SessionInfo{Harness: "claude", NativeID: "lead", Cwd: repo,
		Mode: protocol.ModeBackground, Repo: protocol.RepoInfo{Root: repo, Project: "shop"}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), scaled(20*time.Second))
	defer cancel()
	startRef := protocol.NewID("start")
	bin, err := c.d.harnessBinary("claude")
	if err != nil {
		t.Fatal(err)
	}
	sf, err := c.d.startBackground(ctx, bin, repo, claudeBackground{Name: "shop", Settings: claudeSessionEnv("", protocol.StartIDEnv, startRef), StartRef: startRef}, "", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var id string
	eventually(t, "the member is online", func() bool {
		id = c.d.SessionID("claude", sf.SessionID)
		a := c.agentOf(t, id)
		return a != nil && a.Online
	})
	record, _ := json.Marshal([]map[string]string{{"id": sf.SessionID[:8], "cwd": repo, "state": "done"}})
	if err := os.WriteFile(listing, record, 0o600); err != nil {
		t.Fatal(err)
	}
	first := readClaude(t, repo).Pid

	// What Claude Code leaves behind: no process and no session file.
	if err := os.Remove(filepath.Join(c.sessions, strconv.Itoa(sf.PID)+".json")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(sf.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}

	eventually(t, "the member is resumed and online again", func() bool {
		rec := readClaude(t, repo)
		a := c.agentOf(t, id)
		return rec.Pid != first && argValue(rec.Args, "--resume") == sf.SessionID &&
			c.d.SessionID("claude", sf.SessionID) == id && a != nil && a.Online
	})
}
