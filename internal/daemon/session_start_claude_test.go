package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestClaudeStartBindsByStartRefWithOtherSessionsInFolder(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	repo := newRepo(t, "shop")
	sessDir := t.TempDir()
	// Pre-populate the folder with another live Claude session.
	other := filepath.Join(sessDir, "999999.json")
	if err := os.WriteFile(other, []byte(`{"pid":999999,"sessionId":"sess-other","cwd":"`+repo+`","kind":"bg","status":"idle"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fa := &fakeAdapter{harness: "claude"}
	n := startNode(t, g, nodeOpts{adapter: fa, claudeDir: sessDir, cmdline: "node something"})
	fa.setSessions(protocol.SessionInfo{Harness: "claude", NativeID: "sess-other", Cwd: repo, Status: "idle"})
	eventually(t, "existing session registered", func() bool { return fa.host.SessionID("claude", "sess-other") != "" })

	const startRef = "start_target_1"
	n.d.registerClaudeStart(startRef, repo, "", false)
	defer n.d.forgetClaudeStart(startRef)

	// No start_ref: must not bind the pending start.
	noRef := dialLocal(t, n.sock)
	_, _ = noRef.call("hello", map[string]any{"client": "mcp", "harness": "claude", "native_id": "sess-other", "cwd": repo})
	select {
	case <-n.d.claudeStartClaimed(startRef):
		t.Fatal("hello without start_ref bound the pending start")
	default:
	}

	// Unknown start_ref: must not bind the pending start.
	badRef := dialLocal(t, n.sock)
	_, _ = badRef.call("hello", map[string]any{"client": "mcp", "harness": "claude", "native_id": "sess-new", "cwd": repo, "start_ref": "start_unknown"})
	select {
	case <-n.d.claudeStartClaimed(startRef):
		t.Fatal("hello with unknown start_ref bound the pending start")
	default:
	}

	// Matching start_ref with no <ppid>.json yet: must bind the exact new session.
	good := dialLocal(t, n.sock)
	go func() {
		_, _ = good.call("hello", map[string]any{"client": "mcp", "harness": "claude", "native_id": "sess-new", "cwd": repo, "start_ref": startRef})
	}()
	select {
	case <-n.d.claudeStartClaimed(startRef):
	case <-time.After(2 * time.Second):
		t.Fatal("hello with matching start_ref did not bind the pending start")
	}
	native, _, ok := n.d.claudeStartResult(startRef)
	if !ok || native != "sess-new" {
		t.Fatalf("claimed result = (%q, %v), want (sess-new, true)", native, ok)
	}
	gotLog := n.logs.String()
	if !strings.Contains(gotLog, "start_ref=start_unknown") || !strings.Contains(gotLog, "outcome=skipped") || !strings.Contains(gotLog, "reason=unknown_start") {
		t.Errorf("log missing unknown_start skip line:\n%s", gotLog)
	}
	if !strings.Contains(gotLog, "start_ref="+startRef) || !strings.Contains(gotLog, "session=sess-new") || !strings.Contains(gotLog, "outcome=claimed") {
		t.Errorf("log missing claimed line:\n%s", gotLog)
	}
}

func TestClaudeResumeBindsByStartRefWithOtherSessionsInFolder(t *testing.T) {
	t.Parallel()
	for _, copySession := range []bool{false, true} {
		name := "same-id"
		wantNative := "sess-resume-old"
		if copySession {
			name = "copy-id"
			wantNative = "sess-resume-copy"
		}
		t.Run(name, func(t *testing.T) {
			g := startGateway(t, t.TempDir(), "")
			repo := newRepo(t, "shop")
			sessDir := t.TempDir()
			fa := &fakeAdapter{harness: "claude"}
			n := startNode(t, g, nodeOpts{adapter: fa, claudeDir: sessDir, cmdline: "node something"})
			fa.setSessions(protocol.SessionInfo{Harness: "claude", NativeID: "sess-other", Cwd: repo, Status: "idle"})
			eventually(t, "other session registered", func() bool { return fa.host.SessionID("claude", "sess-other") != "" })

			const startRef = "start_resume_1"
			n.d.registerClaudeStart(startRef, repo, "sess-resume-old", false)
			defer n.d.forgetClaudeStart(startRef)

			// A hello for the other session with an unknown start_ref must not claim.
			if outcome, _ := n.d.noteClaudeMCPStart("start_wrong", "sess-other", repo, os.Getpid(), false); outcome == claudeClaimClaimed {
				t.Fatal("unknown start_ref claimed resume")
			}
			// A hello with the matching start_ref claims the resumed (or copied) session ID.
			outcome, _ := n.d.noteClaudeMCPStart(startRef, wantNative, repo, os.Getpid(), false)
			if outcome != claudeClaimClaimed {
				t.Fatalf("resume claim outcome = %v, want %v", outcome, claudeClaimClaimed)
			}
			native, _, ok := n.d.claudeStartResult(startRef)
			if !ok || native != wantNative {
				t.Fatalf("claimed result = (%q, %v), want (%s, true)", native, ok, wantNative)
			}
		})
	}
}

func TestClaudeHookBindsByStartRefAndRejectsMissingOrUnknown(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	repo := newRepo(t, "shop")
	fa := &fakeAdapter{harness: "claude"}
	n := startNode(t, g, nodeOpts{adapter: fa, claudeDir: t.TempDir(), cmdline: "node something"})

	const startRef = "start_hook_1"
	n.d.registerClaudeStart(startRef, repo, "", false)
	defer n.d.forgetClaudeStart(startRef)

	lc := &localConn{d: n.d, peerPID: os.Getpid()}
	ctx := context.Background()

	// No start_ref: does not bind.
	rawNoRef, _ := json.Marshal(protocol.PolicyRequest{Harness: "claude", NativeID: "sess-hook", Event: "SessionStart"})
	if _, err := lc.policyCall(ctx, "cli", nil, rawNoRef); err != nil {
		t.Fatal(err)
	}
	select {
	case <-n.d.claudeStartClaimed(startRef):
		t.Fatal("hook without start_ref bound the start")
	default:
	}

	// Unknown start_ref: does not bind.
	rawBadRef, _ := json.Marshal(protocol.PolicyRequest{Harness: "claude", NativeID: "sess-hook", Event: "SessionStart", StartRef: "start_unknown"})
	if _, err := lc.policyCall(ctx, "cli", nil, rawBadRef); err != nil {
		t.Fatal(err)
	}
	select {
	case <-n.d.claudeStartClaimed(startRef):
		t.Fatal("hook with unknown start_ref bound the start")
	default:
	}

	// Matching start_ref: binds.
	rawGood, _ := json.Marshal(protocol.PolicyRequest{Harness: "claude", NativeID: "sess-hook", Event: "SessionStart", StartRef: startRef})
	if _, err := lc.policyCall(ctx, "cli", nil, rawGood); err != nil {
		t.Fatal(err)
	}
	select {
	case <-n.d.claudeStartClaimed(startRef):
	case <-time.After(2 * time.Second):
		t.Fatal("hook with matching start_ref did not bind the start")
	}
	native, _, ok := n.d.claudeStartResult(startRef)
	if !ok || native != "sess-hook" {
		t.Fatalf("claimed result = (%q, %v), want (sess-hook, true)", native, ok)
	}
	gotLog := n.logs.String()
	if !strings.Contains(gotLog, "start_ref=start_unknown") || !strings.Contains(gotLog, "outcome=skipped") || !strings.Contains(gotLog, "reason=unknown_start") {
		t.Errorf("log missing unknown_start hook skip line:\n%s", gotLog)
	}
	if !strings.Contains(gotLog, "start_ref="+startRef) || !strings.Contains(gotLog, "session=sess-hook") || !strings.Contains(gotLog, "outcome=claimed") {
		t.Errorf("log missing claimed hook line:\n%s", gotLog)
	}
}

func TestClaudeStartRefIsolationAndWrongFolder(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	repo := newRepo(t, "shop")
	otherRepo := newRepo(t, "other")
	fa := &fakeAdapter{harness: "claude"}
	n := startNode(t, g, nodeOpts{adapter: fa, claudeDir: t.TempDir(), cmdline: "node something"})

	n.d.registerClaudeStart("start_owner", repo, "", false)
	defer n.d.forgetClaudeStart("start_owner")
	n.d.registerClaudeStart("start_cto", repo, "", true)
	defer n.d.forgetClaudeStart("start_cto")

	// Wrong folder rejected.
	if outcome, reason := n.d.noteClaudeMCPStart("start_owner", "sess-a", otherRepo, os.Getpid(), false); outcome != claudeClaimSkipped || reason != "wrong_folder" {
		t.Fatalf("wrong folder = (%v, %q), want (skipped, wrong_folder)", outcome, reason)
	}
	// Ordinary start_ref cannot claim cto-mcp.
	if outcome, reason := n.d.noteClaudeMCPStart("start_owner", "sess-a", repo, os.Getpid(), true); outcome != claudeClaimSkipped || reason != "wrong_client" {
		t.Fatalf("ordinary start on cto-mcp = (%v, %q), want (skipped, wrong_client)", outcome, reason)
	}
	// CTO start_ref cannot claim ordinary mcp.
	if outcome, reason := n.d.noteClaudeMCPStart("start_cto", "sess-b", repo, os.Getpid(), false); outcome != claudeClaimSkipped || reason != "wrong_client" {
		t.Fatalf("cto start on mcp = (%v, %q), want (skipped, wrong_client)", outcome, reason)
	}
	// Valid claims succeed.
	if outcome, _ := n.d.noteClaudeMCPStart("start_owner", "sess-a", repo, os.Getpid(), false); outcome != claudeClaimClaimed {
		t.Fatalf("owner claim = %v, want claimed", outcome)
	}
	if outcome, _ := n.d.noteClaudeMCPStart("start_cto", "sess-b", repo, os.Getpid(), true); outcome != claudeClaimClaimed {
		t.Fatalf("cto claim = %v, want claimed", outcome)
	}
}

func TestClaudeStartReportsModelOnSession(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	repo := newRepo(t, "shop")
	c.register(t, repo)
	trustClaudeFolder(t, repo)
	t.Setenv("AGENT_NET_CLAUDE_SESSIONS_DIR", c.sessions)

	var r sessionStartTestResult
	mustJSON(t, c.cli.mustCall("session_start", map[string]any{
		"project": "shop",
		"harness": "claude",
		"model":   "claude-haiku-5-5",
	}), &r)
	t.Cleanup(func() {
		raw, _ := os.ReadFile(filepath.Join(repo, "fake-claude.json"))
		var rec fakeClaudeRecord
		if json.Unmarshal(raw, &rec) == nil && rec.Pgid > 1 {
			syscall.Kill(-rec.Pgid, syscall.SIGKILL)
		}
	})
	eventually(t, "claude start completes", func() bool {
		mustJSON(t, c.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		if r.Status == "failed" {
			t.Fatalf("start failed: %+v", r)
		}
		return r.Status == "started" && r.SessionID != ""
	})
	eventually(t, "claude session shows requested model", func() bool {
		a := c.agentOf(t, r.SessionID)
		return a != nil && a.Model == "claude-haiku-5-5" && a.RequestedModel == "claude-haiku-5-5"
	})
	a := c.agentOf(t, r.SessionID)
	if a == nil || a.Model != "claude-haiku-5-5" || a.RequestedModel != "claude-haiku-5-5" {
		t.Fatalf("registered Claude session = %+v, want model=claude-haiku-5-5 requested_model=claude-haiku-5-5", a)
	}
	if drift := protocol.ModelDrift(a.RequestedModel, a.Model); drift != "" {
		t.Fatalf("unexpected model drift: %q", drift)
	}
	// A harness-reported model in the transcript replaces the fallback and keeps RequestedModel for drift.
	fakeClaudeTranscriptLine(c.sessions, repo, r.NativeID,
		`{"type":"assistant","message":{"role":"assistant","model":"claude-fable-5-2","content":[{"type":"text","text":"ok"}]}}`)
	eventually(t, "reported model wins", func() bool {
		cur := c.agentOf(t, r.SessionID)
		return cur != nil && cur.Model == "claude-fable-5-2" && cur.RequestedModel == "claude-haiku-5-5"
	})
}
