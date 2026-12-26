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
	eventually(t, "claimed hello log line", func() bool {
		gotLog := n.logs.String()
		return strings.Contains(gotLog, "start_ref="+startRef) && strings.Contains(gotLog, "session=sess-new") && strings.Contains(gotLog, "outcome=claimed")
	})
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
	if strings.Contains(gotLog, "start_ref=start_unknown") || strings.Contains(gotLog, "reason=unknown_start") {
		t.Errorf("log unexpectedly recorded unknown_start hook:\n%s", gotLog)
	}
	if strings.Contains(gotLog, "reason=missing_start_ref") {
		t.Errorf("log unexpectedly recorded missing_start_ref hook:\n%s", gotLog)
	}
	if !strings.Contains(gotLog, "start_ref="+startRef) || !strings.Contains(gotLog, "session=sess-hook") || !strings.Contains(gotLog, "outcome=claimed") {
		t.Errorf("log missing claimed hook line:\n%s", gotLog)
	}
}

func TestClaudeHookSilentForUnknownAndLogsOpenStartOutcomes(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	repo := newRepo(t, "shop")
	fa := &fakeAdapter{harness: "claude"}
	n := startNode(t, g, nodeOpts{adapter: fa, claudeDir: t.TempDir(), cmdline: "node something"})

	lc := &localConn{d: n.d, peerPID: os.Getpid()}
	ctx := context.Background()

	// Running session carries its session ID as start_ref (no open start).
	const runningRef = "s_497b6837220c0c89"
	const nativeID = "sess-running"
	calls := []struct {
		name string
		fn   func() error
	}{
		{"UserPromptSubmit", func() error {
			raw, _ := json.Marshal(protocol.PolicyRequest{Harness: "claude", NativeID: nativeID, Event: "UserPromptSubmit", StartRef: runningRef})
			_, err := lc.policyCall(ctx, "cli", nil, raw)
			return err
		}},
		{"waiting", func() error {
			raw, _ := json.Marshal(protocol.WaitingRequest{Harness: "claude", NativeID: nativeID, StartRef: runningRef})
			_, err := lc.waitingCall(ctx, "cli", nil, raw)
			return err
		}},
		{"urgent_take", func() error {
			raw, _ := json.Marshal(protocol.UrgentTakeRequest{Harness: "claude", NativeID: nativeID, StartRef: runningRef})
			_, err := lc.urgentTakeCall(ctx, "cli", nil, raw)
			return err
		}},
		{"tool_decide", func() error {
			raw, _ := json.Marshal(protocol.ToolDecideRequest{Harness: "claude", NativeID: nativeID, Tool: "Bash", Folder: repo, StartRef: runningRef})
			_, err := lc.toolDecideCall(ctx, "cli", nil, raw)
			return err
		}},
		{"PostCompact", func() error {
			raw, _ := json.Marshal(protocol.CompactionRequest{Harness: "claude", NativeID: nativeID, StartRef: runningRef})
			_, err := lc.compactionCall(ctx, "cli", raw)
			return err
		}},
	}
	for _, tc := range calls {
		if err := tc.fn(); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}
	if got := n.logs.String(); strings.Contains(got, "claude hook:") {
		t.Fatalf("running session hooks with unknown start_ref logged lines:\n%s", got)
	}

	// Real skip on an open start (wrong_client on a CTO start) still logs.
	const ctoRef = "start_hook_cto"
	n.d.registerClaudeStart(ctoRef, repo, "", true)
	defer n.d.forgetClaudeStart(ctoRef)
	n.d.claimClaudeHookStart("UserPromptSubmit", ctoRef, "sess-wrong", repo, os.Getpid())

	// Claim on an open start still logs claimed.
	const openRef = "start_hook_open"
	n.d.registerClaudeStart(openRef, repo, "", false)
	defer n.d.forgetClaudeStart(openRef)
	n.d.claimClaudeHookStart("SessionStart", openRef, "sess-new", repo, os.Getpid())

	// Subsequent hook against the now-closed start writes no log line.
	n.d.claimClaudeHookStart("UserPromptSubmit", openRef, "sess-new", repo, os.Getpid())

	got := n.logs.String()
	if !strings.Contains(got, "start_ref="+ctoRef) || !strings.Contains(got, "outcome=skipped") || !strings.Contains(got, "reason=wrong_client") {
		t.Errorf("log missing wrong_client skip for open start:\n%s", got)
	}
	if !strings.Contains(got, "start_ref="+openRef) || !strings.Contains(got, "outcome=claimed") {
		t.Errorf("log missing claimed line for open start:\n%s", got)
	}
	if strings.Contains(got, "reason=already_closed") {
		t.Errorf("log unexpectedly recorded already_closed hook:\n%s", got)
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

// A Claude resume whose MCP hello reports a new session ID without writing a
// transcript must keep the source native ID until the new transcript exists, so
// stopping before any turn and resuming again still targets the existing
// source transcript.
func TestClaudeResumeWithoutTranscriptKeepsSourceIDAcrossStop(t *testing.T) {
	t.Setenv("FAKE_CLAUDE_NEW_RESUME_ID", "1")
	t.Setenv(envFakeClaudeNoResumeTranscript, "1")
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	repo := newRepo(t, "shop")
	c.register(t, repo)

	source := "11111111-0000-4000-8000-000000000000"
	fakeClaudeTranscriptLine(c.sessions, repo, source, `{"type":"user","message":{"role":"user","content":"initial"}}`)
	projectsDir := filepath.Join(filepath.Dir(c.sessions), "projects")
	if ClaudeTranscriptPath(projectsDir, source, repo) == "" {
		t.Fatal("missing source transcript fixture")
	}

	id, err := g.gw.Store().UpsertSession(c.d.cfg.NodeID, protocol.SessionInfo{
		Harness: "claude", NativeID: source, Cwd: repo, Name: "shop",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.gw.Store().SetSessionOffline(c.d.cfg.NodeID, id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killFakeClaude(t, repo) })

	// First resume gets a new native ID from MCP hello with no transcript.
	var r1 sessionStartTestResult
	mustJSON(t, c.cli.mustCall("session_resume", map[string]string{"session_id": id}), &r1)
	eventually(t, "first resume started", func() bool {
		mustJSON(t, c.cli.mustCall("session_start_get", map[string]string{"id": r1.ID}), &r1)
		if r1.Status == "failed" {
			t.Fatalf("first resume failed: %+v", r1)
		}
		return r1.Status == "started"
	})
	rec1 := readClaude(t, repo)
	if rec1.Session == source {
		t.Fatalf("fake did not assign a new session ID on resume: %+v", rec1)
	}
	if ClaudeTranscriptPath(projectsDir, rec1.Session, repo) != "" {
		t.Fatalf("unexpected transcript for unwritten resume copy %s", rec1.Session)
	}

	// Stop before any turn happens, then wait for the session to go offline.
	c.cli.mustCall("session_stop", map[string]string{"session_id": id})
	eventually(t, "session offline after stop", func() bool {
		a := c.agentOf(t, id)
		return a != nil && !a.Online
	})

	// Second resume must still target an ID whose transcript exists (source).
	var r2 sessionStartTestResult
	mustJSON(t, c.cli.mustCall("session_resume", map[string]string{"session_id": id}), &r2)
	eventually(t, "second resume started", func() bool {
		mustJSON(t, c.cli.mustCall("session_start_get", map[string]string{"id": r2.ID}), &r2)
		if r2.Status == "failed" {
			t.Fatalf("second resume failed: %+v", r2)
		}
		return r2.Status == "started"
	})
	rec2 := readClaude(t, repo)
	target := argValue(rec2.Args, "--resume")
	if target != source {
		t.Fatalf("second resume targeted %q (transcript exists=%t), want %q",
			target, ClaudeTranscriptPath(projectsDir, target, repo) != "", source)
	}
	if ClaudeTranscriptPath(projectsDir, target, repo) == "" {
		t.Fatalf("second resume targeted %q which has no transcript", target)
	}
}

// Once a resumed copy writes its transcript on a turn, the session moves its
// native ID to that new ID so a subsequent stop and resume continues the new
// conversation.
func TestClaudeResumeMovesToNewIDOnceTranscriptExists(t *testing.T) {
	t.Setenv("FAKE_CLAUDE_NEW_RESUME_ID", "1")
	t.Setenv(envFakeClaudeNoResumeTranscript, "1")
	t.Setenv(envFakeClaudeTranscribe, "1")
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	repo := newRepo(t, "shop")
	c.register(t, repo)

	source := "22222222-0000-4000-8000-000000000000"
	fakeClaudeTranscriptLine(c.sessions, repo, source, `{"type":"user","message":{"role":"user","content":"initial"}}`)
	projectsDir := filepath.Join(filepath.Dir(c.sessions), "projects")

	id, err := g.gw.Store().UpsertSession(c.d.cfg.NodeID, protocol.SessionInfo{
		Harness: "claude", NativeID: source, Cwd: repo, Name: "shop",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.gw.Store().SetSessionOffline(c.d.cfg.NodeID, id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killFakeClaude(t, repo) })

	var r1 sessionStartTestResult
	mustJSON(t, c.cli.mustCall("session_resume", map[string]string{"session_id": id}), &r1)
	eventually(t, "first resume started", func() bool {
		mustJSON(t, c.cli.mustCall("session_start_get", map[string]string{"id": r1.ID}), &r1)
		if r1.Status == "failed" {
			t.Fatalf("first resume failed: %+v", r1)
		}
		return r1.Status == "started"
	})
	rec1 := readClaude(t, repo)
	if r1.NativeID != rec1.Session || rec1.Session == source {
		t.Fatalf("first resume native=%q session=%q, want new ID != %q", r1.NativeID, rec1.Session, source)
	}
	if ClaudeTranscriptPath(projectsDir, rec1.Session, repo) != "" {
		t.Fatalf("unexpected transcript for unwritten resume copy %s", rec1.Session)
	}

	// Send a message so the resumed copy writes its transcript.
	if _, err := c.cli.call("owner_send", protocol.OwnerSendRequest{To: id, Body: "take a turn"}); err != nil {
		t.Fatalf("owner_send: %v", err)
	}
	eventually(t, "new transcript exists", func() bool {
		return ClaudeTranscriptPath(projectsDir, rec1.Session, repo) != ""
	})

	c.cli.mustCall("session_stop", map[string]string{"session_id": id})
	eventually(t, "session offline after stop", func() bool {
		a := c.agentOf(t, id)
		return a != nil && !a.Online
	})

	var r2 sessionStartTestResult
	mustJSON(t, c.cli.mustCall("session_resume", map[string]string{"session_id": id}), &r2)
	eventually(t, "second resume started", func() bool {
		mustJSON(t, c.cli.mustCall("session_start_get", map[string]string{"id": r2.ID}), &r2)
		if r2.Status == "failed" {
			t.Fatalf("second resume failed: %+v", r2)
		}
		return r2.Status == "started"
	})
	rec2 := readClaude(t, repo)
	if got := argValue(rec2.Args, "--resume"); got != rec1.Session {
		t.Fatalf("second resume targeted %q, want %q", got, rec1.Session)
	}
}

// A background wake whose resumed copy reports a new session ID without
// writing a transcript keeps the source native ID until the transcript exists,
// so stopping and resuming again still targets the existing source transcript.
func TestClaudeWakeWithoutTranscriptKeepsSourceIDAcrossStop(t *testing.T) {
	t.Setenv("FAKE_CLAUDE_NEW_RESUME_ID", "1")
	t.Setenv(envFakeClaudeNoResumeTranscript, "1")
	r := newWakeRig(t, "done")
	r.c.register(t, r.repo)
	fakeClaudeTranscriptLine(r.c.sessions, r.repo, wakeNative, `{"type":"user","message":{"role":"user","content":"initial"}}`)
	projectsDir := filepath.Join(filepath.Dir(r.c.sessions), "projects")
	t.Cleanup(func() { killFakeClaude(t, r.repo) })

	r.send(t, "wake without transcript")
	eventually(t, "woken session online", func() bool {
		a := r.c.agentOf(t, r.id)
		return a != nil && a.Online
	})
	rec1 := readClaude(t, r.repo)
	if rec1.Session == wakeNative {
		t.Fatalf("fake did not assign a new session ID on wake: %+v", rec1)
	}
	if ClaudeTranscriptPath(projectsDir, rec1.Session, r.repo) != "" {
		t.Fatalf("unexpected transcript for unwritten wake copy %s", rec1.Session)
	}

	r.c.cli.mustCall("session_stop", map[string]string{"session_id": r.id})
	eventually(t, "woken session offline after stop", func() bool {
		a := r.c.agentOf(t, r.id)
		return a != nil && !a.Online
	})

	var res sessionStartTestResult
	mustJSON(t, r.c.cli.mustCall("session_resume", map[string]string{"session_id": r.id}), &res)
	eventually(t, "resume after wake stop started", func() bool {
		mustJSON(t, r.c.cli.mustCall("session_start_get", map[string]string{"id": res.ID}), &res)
		if res.Status == "failed" {
			t.Fatalf("resume failed: %+v", res)
		}
		return res.Status == "started"
	})
	rec2 := readClaude(t, r.repo)
	if got := argValue(rec2.Args, "--resume"); got != wakeNative {
		t.Fatalf("resume after wake stop targeted %q, want %q", got, wakeNative)
	}
}

func TestClaudeResumeKeepsModelAndExplicitWins(t *testing.T) {
	t.Setenv("FAKE_CLAUDE_NEW_RESUME_ID", "1")
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	repo := newRepo(t, "shop")
	c.register(t, repo)
	trustClaudeFolder(t, repo)
	t.Setenv("AGENT_NET_CLAUDE_SESSIONS_DIR", c.sessions)
	t.Cleanup(func() { killFakeClaude(t, repo) })

	var r sessionStartTestResult
	mustJSON(t, c.cli.mustCall("session_start", map[string]any{
		"project": "shop",
		"harness": "claude",
		"model":   "claude-haiku-5-5",
	}), &r)
	eventually(t, "claude start completes", func() bool {
		mustJSON(t, c.cli.mustCall("session_start_get", map[string]string{"id": r.ID}), &r)
		if r.Status == "failed" {
			t.Fatalf("start failed: %+v", r)
		}
		return r.Status == "started" && r.SessionID != ""
	})
	id := r.SessionID
	eventually(t, "start shows requested model", func() bool {
		a := c.agentOf(t, id)
		return a != nil && a.Model == "claude-haiku-5-5" && a.RequestedModel == "claude-haiku-5-5"
	})

	// Stop and resume with no model: must launch with --model claude-haiku-5-5 and show it.
	c.cli.mustCall("session_stop", map[string]string{"session_id": id})
	eventually(t, "session offline after stop", func() bool {
		a := c.agentOf(t, id)
		return a != nil && !a.Online
	})
	var r1 sessionStartTestResult
	mustJSON(t, c.cli.mustCall("session_resume", map[string]any{"session_id": id}), &r1)
	eventually(t, "first resume started", func() bool {
		mustJSON(t, c.cli.mustCall("session_start_get", map[string]string{"id": r1.ID}), &r1)
		if r1.Status == "failed" {
			t.Fatalf("first resume failed: %+v", r1)
		}
		return r1.Status == "started"
	})
	if got := argValue(readClaude(t, repo).Args, "--model"); got != "claude-haiku-5-5" {
		t.Fatalf("resume without model launched with --model %q, want claude-haiku-5-5", got)
	}
	eventually(t, "resumed session keeps model", func() bool {
		a := c.agentOf(t, id)
		return a != nil && a.Online && a.Model == "claude-haiku-5-5" && a.RequestedModel == "claude-haiku-5-5"
	})

	// Stop and resume with an explicit model: the explicit model wins.
	c.cli.mustCall("session_stop", map[string]string{"session_id": id})
	eventually(t, "session offline before explicit resume", func() bool {
		a := c.agentOf(t, id)
		return a != nil && !a.Online
	})
	var r2 sessionStartTestResult
	mustJSON(t, c.cli.mustCall("session_resume", map[string]any{"session_id": id, "model": "claude-sonnet-5-5"}), &r2)
	eventually(t, "explicit resume started", func() bool {
		mustJSON(t, c.cli.mustCall("session_start_get", map[string]string{"id": r2.ID}), &r2)
		if r2.Status == "failed" {
			t.Fatalf("explicit resume failed: %+v", r2)
		}
		return r2.Status == "started"
	})
	if got := argValue(readClaude(t, repo).Args, "--model"); got != "claude-sonnet-5-5" {
		t.Fatalf("resume with explicit model launched with --model %q, want claude-sonnet-5-5", got)
	}
	eventually(t, "explicit resumed model shown", func() bool {
		a := c.agentOf(t, id)
		return a != nil && a.Online && a.Model == "claude-sonnet-5-5" && a.RequestedModel == "claude-sonnet-5-5"
	})
}
