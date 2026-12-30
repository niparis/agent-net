package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

const (
	refusedModelText   = "There's an issue with the selected model (claude-nope-1). It may not exist or you may not have access to it. Run /model to pick a different model."
	fakeClaudeAnswered = `{"type":"assistant","timestamp":"2026-12-30T09:00:00Z","message":{"role":"assistant","model":"claude-opus-5-6","content":[{"type":"text","text":"ok"}]}}`
)

func fakeClaudeRefusedLine() string {
	line, _ := json.Marshal(map[string]any{"type": "assistant", "error": "model_not_found", "isApiErrorMessage": true,
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"message":   map[string]any{"role": "assistant", "model": "<synthetic>", "content": []any{map[string]string{"type": "text", "text": refusedModelText}}}})
	return string(line)
}

// startedClaude waits until the start record says started.
func startedClaude(t *testing.T, c *workerNode, id string) protocol.StartedSession {
	t.Helper()
	var r protocol.StartedSession
	eventually(t, "the Claude start is up", func() bool {
		mustJSON(t, c.cli.mustCall("session_start_get", map[string]string{"id": id}), &r)
		if r.Status == "failed" {
			t.Fatalf("start failed: %+v", r)
		}
		return r.Status == "started"
	})
	return r
}

// requireFailedFirstTurn checks everything a refused first turn must leave: a
// failed record with the cause, one log line, one gateway event, one notice to
// the session that asked, and no online session.
func requireFailedFirstTurn(t *testing.T, g *testGateway, n *workerNode, startID, sessionID string, asker *Daemon) {
	t.Helper()
	var r protocol.StartedSession
	eventually(t, "the start is marked failed", func() bool {
		mustJSON(t, n.cli.mustCall("session_start_get", map[string]string{"id": startID}), &r)
		return r.Status == "failed"
	})
	if r.ErrorCode != protocol.StartErrorModelRefused || !strings.Contains(r.Error, "issue with the selected model") || !strings.Contains(r.Error, sessionID) {
		t.Fatalf("failed start = %+v", r)
	}
	eventually(t, "the session is offline", func() bool {
		a := n.agentOf(t, sessionID)
		return a != nil && !a.Online && strings.Contains(a.TurnError, "issue with the selected model")
	})
	if lines := n.logs.lines("event=session.start_failed", "start="+startID); len(lines) != 1 {
		t.Fatalf("want one failure log line, got %q", lines)
	}
	events, err := g.gw.Store().Events("session.start_failed")
	if err != nil || len(events) != 1 || !strings.Contains(events[0], startID) {
		t.Fatalf("failure events: %v %v", events, err)
	}
	var notices []string
	msgs, err := g.gw.Store().Messages(asker.NodeID(), protocol.QueryMessages{SessionID: asker.ctoSessionID()})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if strings.Contains(m.Body, startID) {
			notices = append(notices, m.Body)
		}
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "model_not_found") || !strings.Contains(notices[0], "issue with the selected model") {
		t.Fatalf("notices to the asking session = %q", notices)
	}
}

// The incident of 2026-12-30: the CTO started a Claude session with a model
// the provider does not know. The first turn failed and the session stayed
// online and idle. It must be a failed start, told to the CTO.
func TestClaudeFirstTurnModelRefusalFailsTheStart(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	home := pathTestHome(t)
	c := startClaudeNode(t, g, shortSet)
	repo := newHomeRepo(t, home, "code/garden")
	c.register(t, repo)
	trustClaudeFolder(t, repo)
	registerCTO(t, c.d)
	args, _ := json.Marshal(map[string]any{"action": "session_start", "project": "garden", "harness": "claude", "model": "claude-nope-1", "first_message": "hello"})
	r := startedClaude(t, c.workerNode, ctoStartNow(t, c.d, "session_change", args).ID)
	fakeClaudeTranscriptLine(c.sessions, repo, r.NativeID, fakeClaudeRefusedLine())
	requireFailedFirstTurn(t, g, c.workerNode, r.ID, r.SessionID, c.d)

	// A resume with a good model repairs it. The old error is still the newest
	// entry of the transcript and must not fail the new run.
	t.Setenv(envFakeClaudeNoResumeTranscript, "1")
	resume, _ := json.Marshal(map[string]any{"action": "resume", "session_id": r.SessionID, "model": "claude-opus-5-6:high"})
	if _, err := c.d.runCTOTool(context.Background(), "session_change", resume); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // several discovery passes
	if a := c.agentOf(t, r.SessionID); a == nil || !a.Online || a.TurnError != "" || a.RequestedModel != "claude-opus-5-6:high" {
		t.Fatalf("the repaired session = %+v", a)
	}

	// A resume on another refused model fails again and is told again.
	stop, _ := json.Marshal(map[string]any{"action": "restart", "session_id": r.SessionID, "model": "claude-nope-2"})
	if _, err := c.d.runCTOTool(context.Background(), "session_change", stop); err != nil {
		t.Fatal(err)
	}
	fakeClaudeTranscriptLine(c.sessions, repo, r.NativeID, fakeClaudeRefusedLine())
	eventually(t, "the refused restart is reported", func() bool {
		return len(c.logs.lines("event=session.start_failed", "claude-nope-2")) == 1
	})
	eventually(t, "the session is offline again", func() bool { a := c.agentOf(t, r.SessionID); return a != nil && !a.Online })
}

// The same for a start on another machine: that machine finds the failure and
// the CTO here is told.
func TestRemoteClaudeFirstTurnModelRefusalTellsTheCTO(t *testing.T) {
	f := newCTOControlFixture(t)
	trustClaudeFolder(t, f.repo)
	args, _ := json.Marshal(map[string]any{"action": "session_start", "project": "tenebrae", "node_id": f.remote.d.NodeID(), "harness": "claude", "model": "claude-nope-1", "first_message": "hello"})
	r := startedClaude(t, f.cto, ctoStartNow(t, f.cto.d, "session_change", args).ID)
	fakeClaudeTranscriptLine(f.remote.d.cfg.ClaudeSessionsDir, f.repo, r.NativeID, fakeClaudeRefusedLine())
	requireFailedFirstTurn(t, f.g, f.remote, r.ID, r.SessionID, f.cto.d)
}

// A model error after the model has answered is a failed turn of a running
// session: it shows as the turn error, ends nothing, and an answer clears it.
func TestClaudeLaterModelRefusalIsATurnError(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	repo := newRepo(t, "shop")
	c.register(t, repo)
	trustClaudeFolder(t, repo)
	var r protocol.StartedSession
	mustJSON(t, c.cli.mustCall("session_start", protocol.SessionStartRequest{Project: "shop", Harness: "claude"}), &r)
	r = startedClaude(t, c.workerNode, r.ID)
	fakeClaudeTranscriptLine(c.sessions, repo, r.NativeID, fakeClaudeAnswered)
	fakeClaudeTranscriptLine(c.sessions, repo, r.NativeID, fakeClaudeRefusedLine())
	eventually(t, "the session shows the turn error", func() bool {
		a := c.agentOf(t, r.SessionID)
		return a != nil && strings.Contains(a.TurnError, "issue with the selected model")
	})
	time.Sleep(200 * time.Millisecond) // several discovery passes
	if a := c.agentOf(t, r.SessionID); a == nil || !a.Online {
		t.Fatalf("a later model error ended the session: %+v", a)
	}
	mustJSON(t, c.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
	if r.Status != "started" || len(c.stops()) != 0 {
		t.Fatalf("start record = %+v, stops = %v", r, c.stops())
	}
	fakeClaudeTranscriptLine(c.sessions, repo, r.NativeID, fakeClaudeAnswered)
	eventually(t, "the next answer clears the turn error", func() bool {
		a := c.agentOf(t, r.SessionID)
		return a != nil && a.Online && a.TurnError == ""
	})
}

// A wrong model is corrected on the session itself: resume and restart take a
// model, and later resumes keep it.
func TestCTOResumeAndRestartTakeAModel(t *testing.T) {
	f := newCTOControlFixture(t)
	control := func(action, id string, extra map[string]any) {
		t.Helper()
		args := map[string]any{"action": action, "session_id": id, "reason": "test"}
		for k, v := range extra {
			args[k] = v
		}
		raw, _ := json.Marshal(args)
		if _, err := f.cto.d.runCTOTool(context.Background(), "session_change", raw); err != nil {
			t.Fatalf("%s %v: %v", action, extra, err)
		}
	}
	require := func(step, model, effort string) {
		t.Helper()
		rec := readClaude(t, f.repo)
		if argValue(rec.Args, "--model") != model || argValue(rec.Args, "--effort") != effort {
			t.Fatalf("%s: model %q effort %q, want %q %q", step, argValue(rec.Args, "--model"), argValue(rec.Args, "--effort"), model, effort)
		}
	}
	stored := func(want string) {
		t.Helper()
		eventually(t, "the session keeps the model "+want, func() bool {
			a := f.remote.agentOf(t, f.old)
			return a != nil && a.Online && a.RequestedModel == want
		})
	}
	control("resume", f.old, nil)
	require("resume without a model", "", "")
	f.online(t)
	control("restart", f.old, map[string]any{"model": "claude-opus-5-6:high"})
	require("restart with a model", "claude-opus-5-6", "high")
	stored("claude-opus-5-6:high")
	control("restart", f.old, nil)
	require("restart without a model", "claude-opus-5-6", "high")
	stored("claude-opus-5-6:high")
	control("stop", f.old, nil)
	eventually(t, "the session is offline", func() bool { a := f.remote.agentOf(t, f.old); return a != nil && !a.Online })
	control("resume", f.old, map[string]any{"model": "claude-sonnet-5-6"})
	require("resume with a model", "claude-sonnet-5-6", "")
	stored("claude-sonnet-5-6")
}

// OpenCode keeps a session's model in its service, so a resume cannot change
// it. The CTO is told before anything is stopped.
func TestCTORestartRefusesAModelForOpenCode(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	registerCTO(t, n.d)
	id, err := g.gw.Store().UpsertSession(n.cfg.NodeID, protocol.SessionInfo{Harness: "opencode", NativeID: "ses_1", Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]any{"action": "restart", "session_id": id, "model": "openai/gpt-5.5"})
	if _, err := n.d.runCTOTool(context.Background(), "session_change", args); err == nil || !strings.Contains(err.Error(), "OpenCode") {
		t.Fatalf("restart of an OpenCode session with a model: %v", err)
	}
	if a, err := n.d.agentView(context.Background(), id); err != nil || !a.Online {
		t.Fatalf("the refused restart changed the session: %+v %v", a, err)
	}
}
