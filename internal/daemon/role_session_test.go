package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

// roleSessionHarness starts a gateway and a Claude node with a temp HOME so
// roleSession tests exercise the real sessionStart path in isolation.
func roleSessionHarness(t *testing.T) (*testGateway, *claudeNode) {
	t.Helper()
	g := startGateway(t, t.TempDir(), "")
	n := chiefStartNode(t, g)
	return g, n
}

func TestRoleSessionStartsAndPinsFromSpec(t *testing.T) {
	g, n := roleSessionHarness(t)
	setChiefModels(t, g, "claude · anthropic · claude-opus-5-5")
	dir := filepath.Join(n.d.cfg.StateDir, "role-chief")
	var pinned string
	var starting atomic.Bool
	spec := roleSpec{
		Name:         protocol.RoleChief,
		MCPProfile:   toolcatalog.RoleAgent,
		Folder:       func() string { return dir },
		FirstMessage: "Role start prompt.",
		Starting:     &starting,
		Status: func(context.Context) (roleStatus, error) {
			return roleStatus{}, nil
		},
		Pin: func(_ context.Context, sessionID string) error {
			pinned = sessionID
			return nil
		},
	}
	if err := n.d.ensureRoleSession(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	killRecordedClaude(t, dir)
	if pinned == "" {
		t.Fatal("expected started role session to be pinned")
	}
	rec := readClaude(t, dir)
	if argValue(rec.Args, "--model") != "claude-opus-5-5" || rec.Args[len(rec.Args)-1] != spec.FirstMessage {
		t.Fatalf("args = %v", rec.Args)
	}
}

func TestRoleSessionSkipsWhenOnline(t *testing.T) {
	_, n := roleSessionHarness(t)
	picked := false
	spec := roleSpec{
		Name: "ops",
		Folder: func() string {
			return filepath.Join(n.d.cfg.StateDir, "ops")
		},
		Status: func(context.Context) (roleStatus, error) {
			return roleStatus{SessionID: "s_online", Online: true}, nil
		},
		Pick: func(context.Context) (protocol.RolePickResult, error) {
			picked = true
			return protocol.RolePickResult{}, errors.New("should not pick")
		},
	}
	if err := n.d.ensureRoleSession(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if picked {
		t.Fatal("online role session should not trigger pick or start")
	}
}

func TestRoleSessionSkipsWhenCleared(t *testing.T) {
	_, n := roleSessionHarness(t)
	picked := false
	spec := roleSpec{
		Name: "ops",
		Folder: func() string {
			return filepath.Join(n.d.cfg.StateDir, "ops")
		},
		Status: func(context.Context) (roleStatus, error) {
			return roleStatus{Cleared: true}, nil
		},
		Pick: func(context.Context) (protocol.RolePickResult, error) {
			picked = true
			return protocol.RolePickResult{}, errors.New("should not pick")
		},
	}
	if err := n.d.ensureRoleSession(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if picked {
		t.Fatal("cleared role session should not trigger pick or start")
	}
}

func TestRoleSessionSkipsOfflineWakeableHarness(t *testing.T) {
	g, n := roleSessionHarness(t)
	session, err := g.gw.Store().UpsertSession(n.d.NodeID(), protocol.SessionInfo{
		Harness:  "codex",
		NativeID: "wakeable-role",
		Cwd:      "/w/role",
		Name:     "wakeable role",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.gw.Store().SetSessionOffline(n.d.NodeID(), session); err != nil {
		t.Fatal(err)
	}
	picked := false
	spec := roleSpec{
		Name: "ops",
		Folder: func() string {
			return filepath.Join(n.d.cfg.StateDir, "ops")
		},
		Status: func(context.Context) (roleStatus, error) {
			return roleStatus{SessionID: session, Online: false}, nil
		},
		Pick: func(context.Context) (protocol.RolePickResult, error) {
			picked = true
			return protocol.RolePickResult{}, errors.New("should not pick")
		},
	}
	if err := n.d.ensureRoleSession(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if picked {
		t.Fatal("offline wakeable role session should be left to wake path")
	}
}

func TestRoleLoopFailureRetryBackoffAndGate(t *testing.T) {
	_, n := roleSessionHarness(t)
	var attempts int
	shouldRun := false
	failErr := errors.New("gateway unavailable")
	spec := roleSpec{
		Name:       "ops",
		RetryAfter: 10 * time.Minute,
		ShouldRun:  func() bool { return shouldRun },
		Status: func(context.Context) (roleStatus, error) {
			attempts++
			if failErr != nil {
				return roleStatus{}, failErr
			}
			return roleStatus{SessionID: "s_ok", Online: true}, nil
		},
	}
	var state roleLoopState
	t0 := time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)

	// Gate false: nothing runs.
	state.step(context.Background(), n.d, spec, t0)
	if attempts != 0 {
		t.Fatalf("attempts = %d while ShouldRun is false, want 0", attempts)
	}

	// Gate true, first try fails and arms backoff.
	shouldRun = true
	state.step(context.Background(), n.d, spec, t0)
	if attempts != 1 || !state.failedAt.Equal(t0) {
		t.Fatalf("after first failure: attempts=%d failedAt=%v, want 1 and %v", attempts, state.failedAt, t0)
	}

	// Before RetryAfter elapses, loop skips without calling Status again.
	state.step(context.Background(), n.d, spec, t0.Add(9*time.Minute+59*time.Second))
	if attempts != 1 {
		t.Fatalf("attempts = %d during backoff, want 1", attempts)
	}

	// Once RetryAfter elapses, loop retries and clears failedAt on success.
	failErr = nil
	state.step(context.Background(), n.d, spec, t0.Add(10*time.Minute))
	if attempts != 2 || !state.failedAt.IsZero() {
		t.Fatalf("after retry success: attempts=%d failedAt=%v, want 2 and zero", attempts, state.failedAt)
	}
}

func TestRoleLoopStopsOnContextCancel(t *testing.T) {
	_, n := roleSessionHarness(t)
	ticked := make(chan struct{}, 1)
	spec := roleSpec{
		Name:      "ops",
		LoopEvery: 5 * time.Millisecond,
		Status: func(context.Context) (roleStatus, error) {
			select {
			case ticked <- struct{}{}:
			default:
			}
			return roleStatus{SessionID: "s_online", Online: true}, nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		n.d.runRoleLoop(ctx, spec)
	}()
	select {
	case <-ticked:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("role loop did not tick")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("role loop did not stop after cancel")
	}
}

func TestRoleSessionCustomComposableRole(t *testing.T) {
	_, n := roleSessionHarness(t)
	dir := filepath.Join(n.d.cfg.StateDir, "custom-architect")
	var pinned string
	spec := roleSpec{
		Name:         "architect",
		MCPProfile:   toolcatalog.RoleCTO,
		Folder:       func() string { return dir },
		FirstMessage: "You are the custom architect role.",
		Skills:       []string{"agent-net-setup"},
		Status: func(context.Context) (roleStatus, error) {
			return roleStatus{}, nil
		},
		Pick: func(context.Context) (protocol.RolePickResult, error) {
			return protocol.RolePickResult{
				Harness: "claude",
				Model:   "claude-opus-5-5",
			}, nil
		},
		Pin: func(_ context.Context, sessionID string) error {
			pinned = sessionID
			return nil
		},
	}
	if err := n.d.ensureRoleSession(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	killRecordedClaude(t, dir)
	if pinned == "" {
		t.Fatal("custom composable role was not pinned")
	}
	rec := readClaude(t, dir)
	if argValue(rec.Args, "--model") != "claude-opus-5-5" || rec.Args[len(rec.Args)-1] != spec.FirstMessage {
		t.Fatalf("custom role args = %v", rec.Args)
	}
	if _, ok := rec.Settings["autoMemoryEnabled"]; ok {
		t.Fatalf("custom role unexpectedly inherited chief-only settings: %v", rec.Settings)
	}
}

func TestRoleSessionComposableClaudeOptions(t *testing.T) {
	_, n := roleSessionHarness(t)
	dir := filepath.Join(n.d.cfg.StateDir, "composable-claude")
	spec := roleSpec{
		Name:          "architect",
		MCPProfile:    toolcatalog.RoleCTO,
		AutoMemoryOff: true,
		FullPower:     true,
		Folder:        func() string { return dir },
		InitialPrompt: "You manage architecture decisions.",
		FirstMessage:  "Check the queue.",
		Skills:        []string{"agent-net-setup"},
		Status: func(context.Context) (roleStatus, error) {
			return roleStatus{}, nil
		},
		Pick: func(context.Context) (protocol.RolePickResult, error) {
			return protocol.RolePickResult{Harness: "claude", Model: "claude-opus-5-5"}, nil
		},
	}
	if err := n.d.ensureRoleSession(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	killRecordedClaude(t, dir)
	rec := readClaude(t, dir)
	if off, ok := rec.Settings["autoMemoryEnabled"].(bool); !ok || off {
		t.Fatalf("autoMemoryEnabled = %v, want false", rec.Settings["autoMemoryEnabled"])
	}
	if rec.Settings["crossSessionInbound"] != "accept" {
		t.Fatalf("crossSessionInbound = %v, want accept", rec.Settings["crossSessionInbound"])
	}
	mcpCfg := argValue(rec.Args, "--mcp-config")
	if !strings.Contains(mcpCfg, `"cto-mcp"`) || !slices.Contains(rec.Args, "--strict-mcp-config") {
		t.Fatalf("expected CTO MCP profile flags, args = %v", rec.Args)
	}
	sysPrompt := argValue(rec.Args, "--append-system-prompt")
	if !strings.Contains(sysPrompt, spec.InitialPrompt) || !strings.Contains(sysPrompt, "agent-net-setup") {
		t.Fatalf("--append-system-prompt = %q, want initial prompt and skill", sysPrompt)
	}
	if rec.Args[len(rec.Args)-1] != spec.FirstMessage {
		t.Fatalf("last arg = %q, want %q", rec.Args[len(rec.Args)-1], spec.FirstMessage)
	}
}

func TestRoleSessionComposableCodexOptions(t *testing.T) {
	n, _, f := codexRoleFixture(t)
	t.Run("cto_profile_and_full_power", func(t *testing.T) {
		r, err := n.d.prepareOwnerCodex(context.Background(), protocol.StartedSession{
			ID:            "start_composable_cto",
			Harness:       "codex",
			Path:          t.TempDir(),
			Model:         "gpt-fake:high",
			MCPProfile:    string(toolcatalog.RoleCTO),
			AutoMemoryOff: true,
			FullPower:     true,
			InitialPrompt: "Operate as composable CTO.",
			RoleSkills:    []string{"agent-net-setup"},
		})
		if err != nil {
			t.Fatal(err)
		}
		params := sharedThreadParams(f, r.NativeID)
		if params["approvalPolicy"] != "never" || params["sandbox"] != "danger-full-access" {
			t.Fatalf("codex CTO full-power policy = %v", params)
		}
		dev, _ := params["developerInstructions"].(string)
		if !strings.Contains(dev, "Operate as composable CTO.") || !strings.Contains(dev, "agent-net-setup") {
			t.Fatalf("developerInstructions = %q, want initial prompt and skills", dev)
		}
		cfg, _ := params["config"].(map[string]any)
		servers, _ := cfg["mcp_servers"].(map[string]any)
		ctoSrv, _ := servers[ctoCodexMCP].(map[string]any)
		if ctoSrv == nil {
			t.Fatalf("config.mcp_servers = %v, want %s", servers, ctoCodexMCP)
		}
		if cfg["model_reasoning_effort"] != "high" {
			t.Fatalf("model_reasoning_effort = %v, want high", cfg["model_reasoning_effort"])
		}
	})
	t.Run("agent_profile_full_power", func(t *testing.T) {
		r, err := n.d.prepareOwnerCodex(context.Background(), protocol.StartedSession{
			ID:         "start_composable_agent",
			Harness:    "codex",
			Path:       t.TempDir(),
			MCPProfile: string(toolcatalog.RoleAgent),
			FullPower:  true,
		})
		if err != nil {
			t.Fatal(err)
		}
		params := sharedThreadParams(f, r.NativeID)
		cfg := requireCodexRolePolicy(t, params)
		if _, hasMCP := cfg["mcp_servers"]; hasMCP {
			t.Fatalf("agent profile unexpectedly set CTO mcp_servers: %v", cfg)
		}
	})
}

func TestRoleSessionComposableOpenCodeOptions(t *testing.T) {
	n, state := openCodeRoleFixture(t)
	dir := t.TempDir()
	var gotPermissions []ctoPermission
	var gotAgent string
	var gotPrompt string
	promptDone := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/session":
			var body struct {
				Agent       string          `json:"agent"`
				Permissions []ctoPermission `json:"permissions"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			gotAgent = body.Agent
			gotPermissions = body.Permissions
			helloOpenCode(t, n.node, "ses_comp", dir)
			encoded, _ := json.Marshal(body.Permissions)
			fmt.Fprintf(w, `{"data":{"id":"ses_comp","permissions":%s}}`, encoded)
		case "POST /api/session/ses_comp/prompt":
			var body struct {
				Text string `json:"text"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			gotPrompt = body.Text
			select {
			case promptDone <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	writeOwnerOpenCodeService(t, state, server.URL)

	r := protocol.StartedSession{
		ID:            "start_comp_oc",
		Harness:       "opencode",
		Path:          dir,
		MCPProfile:    string(toolcatalog.RoleCTO),
		AutoMemoryOff: true,
		FullPower:     true,
		InitialPrompt: "Composable OpenCode instructions.",
		RoleSkills:    []string{"agent-net-setup"},
	}
	if _, err := n.d.startOwnerOpenCode(context.Background(), r, "Handle pending work.", "", "", false, false, false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-promptDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OpenCode initial prompt")
	}
	if gotAgent != string(toolcatalog.RoleCTO) {
		t.Fatalf("OpenCode session agent = %q, want %q", gotAgent, toolcatalog.RoleCTO)
	}
	if len(gotPermissions) != 1 || gotPermissions[0] != (ctoPermission{Action: "*", Resource: "*", Effect: "allow"}) {
		t.Fatalf("OpenCode permissions = %v, want allow-all", gotPermissions)
	}
	if !strings.Contains(gotPrompt, "Composable OpenCode instructions.") || !strings.Contains(gotPrompt, "agent-net-setup") || !strings.Contains(gotPrompt, "Handle pending work.") {
		t.Fatalf("OpenCode prompt = %q, want initial prompt, skills and first message", gotPrompt)
	}
}

func TestRoleSessionRefusesUntrustedCTOMCPProfile(t *testing.T) {
	_, n := roleSessionHarness(t)
	dir := filepath.Join(n.d.cfg.StateDir, "untrusted-cto")

	// Direct sessionStart without local daemon role context must fail.
	_, err := n.d.sessionStart(context.Background(), protocol.SessionStartRequest{
		Path:       dir,
		Create:     true,
		Harness:    "claude",
		MCPProfile: string(toolcatalog.RoleCTO),
	})
	if err == nil || !strings.Contains(err.Error(), "mcp_profile") {
		t.Fatalf("untrusted sessionStart err = %v, want mcp_profile refusal", err)
	}

	// Local CLI / socket caller sending mcp_profile="cto" over OpSessionStart must fail.
	cli := cliClient(t, n.node)
	_, rawErr := cli.call(protocol.OpSessionStart, map[string]any{
		"path":        dir,
		"create":      true,
		"harness":     "claude",
		"mcp_profile": string(toolcatalog.RoleCTO),
	})
	if rawErr == nil || !strings.Contains(rawErr.Error(), "mcp_profile") {
		t.Fatalf("socket OpSessionStart err = %v, want mcp_profile refusal", rawErr)
	}

	// Relayed sessionOwnerRelay frame requesting mcp_profile="cto" must fail.
	owner := n.d.ownerSessionID()
	frame, _ := json.Marshal(protocol.SessionOwnerRequest{
		Owner:    owner,
		FromNode: n.d.NodeID(),
		SessionStartRequest: protocol.SessionStartRequest{
			Path:       dir,
			Create:     true,
			Harness:    "claude",
			MCPProfile: string(toolcatalog.RoleCTO),
		},
	})
	_, relayErr := n.d.sessionOwnerRelay(context.Background(), protocol.FrameSessionOwnerStart, frame)
	if relayErr == nil || !strings.Contains(relayErr.Error(), "mcp_profile") {
		t.Fatalf("relayed sessionOwnerRelay err = %v, want mcp_profile refusal", relayErr)
	}
}

func TestRoleHandoverWritesNoteAndSwitchesConversations(t *testing.T) {
	g, n := roleSessionHarness(t)
	baseTime := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	now := baseTime
	n.d.ctoNow = func() time.Time { return now }

	for _, tc := range []struct {
		name string
		spec roleSpec
	}{
		{name: "chief", spec: n.d.chiefRoleSpec()},
		{name: "cto", spec: n.d.ctoRoleSpec(context.Background())},
		{name: "custom_role", spec: roleSpec{Name: "architect", ErrorLabel: "the architect", MCPProfile: toolcatalog.RoleAgent}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sid, err := g.gw.Store().UpsertSession(n.d.NodeID(), protocol.SessionInfo{
				Harness:  "claude",
				NativeID: "native-" + tc.name,
				Cwd:      "/w/" + tc.name,
				Repo:     protocol.RepoInfo{Project: tc.name},
				Name:     tc.name,
			})
			if err != nil {
				t.Fatal(err)
			}
			// Record a fresh codex conversation (2 hours old) and a stale opencode conversation (30 hours old).
			now = baseTime.Add(-2 * time.Hour)
			if err := n.d.setRoleConversation(sid, "codex", "thread-fresh-"+tc.name); err != nil {
				t.Fatal(err)
			}
			now = baseTime.Add(-30 * time.Hour)
			if err := n.d.setRoleConversation(sid, "opencode", "ses-stale-"+tc.name); err != nil {
				t.Fatal(err)
			}

			// Switch to codex: fresh conversation should be preserved and returned.
			now = baseTime
			res, err := n.d.roleHandover(context.Background(), roleHandoverRequest{
				Spec:      tc.spec,
				SessionID: sid,
				From:      "claude",
				To:        "codex",
				LocalWork: "no busy turn",
			})
			if err != nil {
				t.Fatal(err)
			}
			if res.NoteName == "" || !strings.HasPrefix(res.NoteName, "handover-") {
				t.Fatalf("NoteName = %q, want handover-*", res.NoteName)
			}
			if !res.Resumed || res.NativeID != "thread-fresh-"+tc.name {
				t.Fatalf("fresh switch = %+v, want resumed thread-fresh-%s", res, tc.name)
			}

			// Verify the mechanical handover note landed in the gateway store for this session.
			foundNotes, err := g.gw.Store().FindNotes(sid, protocol.NotesFindRequest{Name: res.NoteName})
			if err != nil || len(foundNotes.Notes) != 1 {
				t.Fatalf("FindNotes(%s) = %d, err=%v", res.NoteName, len(foundNotes.Notes), err)
			}
			if !strings.Contains(foundNotes.Notes[0].Body, "from claude to codex") || !strings.Contains(foundNotes.Notes[0].Body, "no busy turn") {
				t.Fatalf("handover note body = %q", foundNotes.Notes[0].Body)
			}

			// Switch to opencode: stale conversation (>24h) should be dropped and not resumed.
			now = baseTime.Add(time.Second)
			res2, err := n.d.roleHandover(context.Background(), roleHandoverRequest{
				Spec:      tc.spec,
				SessionID: sid,
				From:      "codex",
				To:        "opencode",
				LocalWork: "idle",
			})
			if err != nil {
				t.Fatal(err)
			}
			if res2.Resumed || res2.NativeID != "" {
				t.Fatalf("stale switch = %+v, want fresh start (not resumed)", res2)
			}
			if got, err := n.d.roleConversation(sid, "opencode"); err != nil || got != "" {
				t.Fatalf("stale opencode row = %q err=%v, want cleared", got, err)
			}
		})
	}
}

// chiefFromCTORoleSpec recreates the chief from the CTO's roleSpec (decision
// 0203, part 2C.5). Only the identity, MCP profile, prompt, first message,
// skills, folder, model list (no Pick, so the chief's own chief.model list is
// read), gateway status and pin, and loop timing change. Nothing else differs.
func chiefFromCTORoleSpec(d *Daemon, cto roleSpec) roleSpec {
	chief := d.chiefRoleSpec()
	spec := cto
	spec.Name = chief.Name
	spec.ErrorLabel = chief.ErrorLabel
	spec.LogPrefix = chief.LogPrefix
	spec.MCPProfile = chief.MCPProfile
	spec.InitialPrompt = chief.InitialPrompt
	spec.FirstMessage = chief.FirstMessage
	spec.Skills = chief.Skills
	spec.Folder = chief.Folder
	spec.Pick = chief.Pick
	spec.ConfigureStart = chief.ConfigureStart
	spec.Status = chief.Status
	spec.Pin = chief.Pin
	spec.LoopEvery = chief.LoopEvery
	spec.RetryAfter = chief.RetryAfter
	spec.ShouldRun = chief.ShouldRun
	spec.Starting = chief.Starting
	return spec
}

// The chief started from the CTO's roleSpec launches and pins exactly as the
// real chief does: same Claude launch input, the chief's model list, the
// chief's folder, and no CTO MCP server or hook.
func TestRoleSessionChiefFromCTORoleSpec(t *testing.T) {
	g, n := roleSessionHarness(t)
	setChiefModels(t, g, "claude · anthropic · claude-opus-5-5")
	ctx := context.Background()
	chief := chiefFromCTORoleSpec(n.d, n.d.ctoRoleSpec(ctx))
	if got, want := chief.claudeStartInput(), n.d.chiefRoleSpec().claudeStartInput(); !reflect.DeepEqual(got, want) {
		t.Fatalf("recreated chief launch input = %+v, want the chief's %+v", got, want)
	}
	if err := n.d.ensureRoleSession(ctx, chief); err != nil {
		t.Fatal(err)
	}
	dir := n.d.chiefFolder()
	killRecordedClaude(t, dir)
	st, err := g.gw.Store().ChiefStatus()
	if err != nil || st.SessionID == "" {
		t.Fatalf("chief status = %+v, err = %v, want the recreated chief pinned", st, err)
	}
	a, ok, err := g.gw.Store().Agent(st.SessionID)
	if err != nil || !ok || a.Harness != "claude" || a.NodeID != n.d.NodeID() {
		t.Fatalf("recreated chief session = %+v ok=%v err=%v", a, ok, err)
	}
	rec := readClaude(t, dir)
	if argValue(rec.Args, "--model") != "claude-opus-5-5" || rec.Args[len(rec.Args)-1] != chiefFirstMessage {
		t.Fatalf("args = %v", rec.Args)
	}
	if contains(rec.Args, "--mcp-config") || contains(rec.Args, "--strict-mcp-config") {
		t.Fatalf("recreated chief carries the CTO MCP config: %v", rec.Args)
	}
	// The agent profile is never admitted to cto-mcp: only the CTO's own
	// private job or server tree is (isCTOPeer).
	if rec.ChildPid <= 1 || n.d.isCTOPeer(rec.ChildPid) {
		t.Fatalf("recreated chief process %d is admitted as a CTO peer", rec.ChildPid)
	}
	if off, ok := rec.Settings["autoMemoryEnabled"].(bool); !ok || off {
		t.Fatalf("autoMemoryEnabled = %v, want false", rec.Settings["autoMemoryEnabled"])
	}
	if _, ok := rec.Settings["hooks"]; ok {
		t.Fatalf("recreated chief carries the CTO hook: %v", rec.Settings)
	}
	if _, ok := rec.Settings["env"]; ok {
		t.Fatalf("recreated chief carries the CTO environment: %v", rec.Settings)
	}
}

// Swapping only the MCP profile to the agent profile removes the CTO's MCP
// server on each harness. The CTO keeps its own server, so the profile alone
// decides it.
func TestRoleSessionMCPProfileIsolation(t *testing.T) {
	ctx := context.Background()
	d := &Daemon{cfg: Config{Exe: "/bin/agent-net", SocketPath: "/run/agent-net.sock", StateDir: t.TempDir()}}
	cto := d.ctoRoleSpec(ctx)
	recreated := chiefFromCTORoleSpec(d, cto)

	t.Run("claude", func(t *testing.T) {
		ctoLaunch := d.claudeStartSpec(ctx, cto.claudeStartInput())
		if !contains(claudeBackgroundArgs(ctoLaunch), "--strict-mcp-config") || !strings.Contains(ctoLaunch.Settings, "tool-decide") {
			t.Fatalf("CTO launch lost its profile: args=%q settings=%s", claudeBackgroundArgs(ctoLaunch), ctoLaunch.Settings)
		}
		launch := d.claudeStartSpec(ctx, recreated.claudeStartInput())
		args := claudeBackgroundArgs(launch)
		for _, flag := range []string{"--mcp-config", "--strict-mcp-config"} {
			if contains(args, flag) {
				t.Errorf("agent profile kept %s: %q", flag, args)
			}
		}
		for _, marker := range []string{"agent-net-cto", "AGENT_NET_CTO", "tool-decide", "PreToolUse", "CLAUDE_CODE_DISABLE_MOUSE"} {
			if strings.Contains(launch.Settings, marker) {
				t.Errorf("agent profile settings carry %q: %s", marker, launch.Settings)
			}
		}
		if len(launch.DropEnv) != 0 {
			t.Errorf("agent profile drops env %v, want none", launch.DropEnv)
		}
	})

	t.Run("codex", func(t *testing.T) {
		n, _, f := codexRoleFixture(t)
		start := func(id string, spec roleSpec) map[string]any {
			r, err := n.d.prepareOwnerCodex(ctx, protocol.StartedSession{
				ID:            id,
				Harness:       "codex",
				Path:          t.TempDir(),
				Model:         "gpt-fake:high",
				MCPProfile:    string(spec.MCPProfile),
				AutoMemoryOff: spec.AutoMemoryOff,
				FullPower:     spec.FullPower,
				InitialPrompt: spec.InitialPrompt,
				RoleSkills:    spec.Skills,
			})
			if err != nil {
				t.Fatal(err)
			}
			return sharedThreadParams(f, r.NativeID)
		}
		ctoParams := start("start_iso_cto", cto)
		cfg, _ := ctoParams["config"].(map[string]any)
		servers, _ := cfg["mcp_servers"].(map[string]any)
		if ctoParams["sandbox"] != "danger-full-access" || servers[ctoCodexMCP] == nil {
			t.Fatalf("CTO codex thread = %v, want danger-full-access with %s", ctoParams, ctoCodexMCP)
		}
		// The agent profile takes the chief's unattended policy: the
		// workspace sandbox with network, and no CTO server.
		params := start("start_iso_chief", recreated)
		cfg = requireCodexRolePolicy(t, params)
		if _, hasMCP := cfg["mcp_servers"]; hasMCP {
			t.Fatalf("recreated chief codex thread carries mcp_servers: %v", cfg)
		}
	})

	t.Run("opencode", func(t *testing.T) {
		ctoCfg := map[string]any{}
		d.applyOpenCodeRoleConfig(cto, ctoCfg)
		if _, ok := ctoCfg["mcp"]; !ok {
			t.Fatalf("CTO OpenCode config lost its MCP server: %v", ctoCfg)
		}
		chiefCfg := map[string]any{}
		d.applyOpenCodeRoleConfig(recreated, chiefCfg)
		if _, ok := chiefCfg["mcp"]; ok {
			t.Fatalf("recreated chief OpenCode config carries the CTO MCP server: %v", chiefCfg)
		}
		agents, _ := chiefCfg["agents"].(map[string]any)
		if _, ok := agents[string(toolcatalog.RoleCTO)]; ok || agents[protocol.RoleChief] == nil {
			t.Fatalf("recreated chief OpenCode agents = %v, want only %q", agents, protocol.RoleChief)
		}
	})
}

// localOnlyStartOptions are the session_start options that only local daemon
// role launches may set. Every other caller is refused for each of them.
var localOnlyStartOptions = []struct {
	// name is the option as the error messages name it.
	name string
	set  func(*protocol.SessionStartRequest)
}{
	{"mcp_profile cto", func(r *protocol.SessionStartRequest) { r.MCPProfile = string(toolcatalog.RoleCTO) }},
	{"full_power", func(r *protocol.SessionStartRequest) { r.FullPower = true }},
	{"role_skills", func(r *protocol.SessionStartRequest) { r.RoleSkills = []string{"agent-net-setup"} }},
	{"initial_prompt", func(r *protocol.SessionStartRequest) { r.InitialPrompt = "Manage the queue." }},
}

func TestRoleSessionRefusesLocalOnlyStartOptions(t *testing.T) {
	_, n := roleSessionHarness(t)
	cli := cliClient(t, n.node)
	owner := n.d.ownerSessionID()
	for _, opt := range localOnlyStartOptions {
		t.Run(strings.ReplaceAll(opt.name, " ", "_"), func(t *testing.T) {
			dir := filepath.Join(n.d.cfg.StateDir, "local-only-"+strings.ReplaceAll(opt.name, " ", "-"))
			req := protocol.SessionStartRequest{Path: dir, Create: true, Harness: "claude"}
			opt.set(&req)

			// Direct sessionStart without local daemon role context.
			_, err := n.d.sessionStart(context.Background(), req)
			if err == nil || !strings.Contains(err.Error(), opt.name) {
				t.Fatalf("untrusted sessionStart err = %v, want %s refusal", err, opt.name)
			}

			// Local CLI / socket caller over OpSessionStart.
			raw, err := json.Marshal(req)
			if err != nil {
				t.Fatal(err)
			}
			var params map[string]any
			if err := json.Unmarshal(raw, &params); err != nil {
				t.Fatal(err)
			}
			_, rawErr := cli.call(protocol.OpSessionStart, params)
			if rawErr == nil || !strings.Contains(rawErr.Error(), opt.name) {
				t.Fatalf("socket OpSessionStart err = %v, want %s refusal", rawErr, opt.name)
			}

			// Relayed sessionOwnerRelay frame from another machine.
			frame, err := json.Marshal(protocol.SessionOwnerRequest{
				Owner:               owner,
				FromNode:            n.d.NodeID(),
				SessionStartRequest: req,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, relayErr := n.d.sessionOwnerRelay(context.Background(), protocol.FrameSessionOwnerStart, frame)
			if relayErr == nil || !strings.Contains(relayErr.Error(), opt.name) {
				t.Fatalf("relayed sessionOwnerRelay err = %v, want %s refusal", relayErr, opt.name)
			}

			// A local role launch must not carry the option to another machine.
			remote := req
			remote.NodeID = "other-node"
			_, err = n.d.sessionStart(withLocalRoleLaunch(context.Background()), remote)
			if err == nil || !strings.Contains(err.Error(), opt.name+" cannot be relayed") {
				t.Fatalf("local role launch relayed err = %v, want %s cannot be relayed", err, opt.name)
			}
		})
	}
}
