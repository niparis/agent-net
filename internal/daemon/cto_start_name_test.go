package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// startNamedDesigner starts a CTO session_start for the project "demo" with
// the given extra fields and returns the finished start.
func startNamedDesigner(t *testing.T, c *claudeNode, repo string, extra map[string]any) protocol.StartedSession {
	t.Helper()
	fields := map[string]any{"action": "session_start", "project": "demo", "harness": "claude"}
	for k, v := range extra {
		fields[k] = v
	}
	args, _ := json.Marshal(fields)
	r := waitSessionStartPath(t, c.workerNode, ctoStartNow(t, c.d, "session_change", args))
	t.Cleanup(func() { killFakeClaude(t, repo) })
	return r
}

func newNamedStartNode(t *testing.T) (*claudeNode, string) {
	t.Helper()
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	repo := newRepo(t, "demo")
	c.register(t, repo)
	trustClaudeFolder(t, repo)
	t.Setenv("AGENT_NET_CLAUDE_SESSIONS_DIR", c.sessions)
	if _, err := c.d.call(context.Background(), "hello", map[string]any{"hostname": "fixture", "version": "v0.4.145", "graph_refs": true}); err != nil {
		t.Fatal(err)
	}
	waitGraphCutover(t, g)
	registerCTO(t, c.d)
	c.cli.mustCall("agent_create", protocol.GraphLifecycleRequest{Name: "demo-designer"})
	return c, repo
}

// The CTO starts "demo Designer" straight into the Agent demo-designer: the
// session joins that Agent and carries the name as an owner name.
func TestCTOSessionStartWithAgentAndName(t *testing.T) {
	c, repo := newNamedStartNode(t)
	r := startNamedDesigner(t, c, repo, map[string]any{"agent_id": "demo-designer", "name": "demo Designer"})
	a := c.agentOf(t, r.SessionID)
	if a == nil || a.AgentID != "demo-designer" || a.Profile.Name != "demo Designer" {
		t.Fatalf("agent and name: %+v", a)
	}
	if r.Error != "" {
		t.Fatalf("start error: %q", r.Error)
	}
}

// Without the two fields a CTO start behaves as before: the Repo owner's
// default Agent and the project name.
func TestCTOSessionStartWithoutAgentAndName(t *testing.T) {
	c, repo := newNamedStartNode(t)
	r := startNamedDesigner(t, c, repo, nil)
	a := c.agentOf(t, r.SessionID)
	if a == nil || a.AgentID != "demo" || a.Profile.Name != "demo" {
		t.Fatalf("default agent and name: %+v", a)
	}
}

// A name the gateway refuses does not undo a session that is already running.
// The start reports the refusal and the session keeps its Agent.
func TestCTOSessionStartNameRefusedKeepsSession(t *testing.T) {
	c, repo := newNamedStartNode(t)
	r := startNamedDesigner(t, c, repo, map[string]any{"agent_id": "demo-designer", "name": "CTO"})
	if !strings.Contains(r.NameError, "reserved") {
		t.Fatalf("name error: %q", r.NameError)
	}
	a := c.agentOf(t, r.SessionID)
	if a == nil || a.AgentID != "demo-designer" {
		t.Fatalf("agent after refused name: %+v", a)
	}
}

// An Agent that does not exist is refused before anything starts. The CTO
// creates the Agent first with graph_change agent_create.
func TestCTOSessionStartUnknownAgentRefused(t *testing.T) {
	c, _ := newNamedStartNode(t)
	args, _ := json.Marshal(map[string]any{"action": "session_start", "project": "demo", "harness": "claude", "agent_id": "nobody", "name": "x"})
	_, err := ctoRunNow(context.Background(), c.d, "session_change", args)
	if err == nil || !strings.Contains(err.Error(), "unknown or tombstoned Agent") {
		t.Fatalf("unknown Agent: %v", err)
	}
}
