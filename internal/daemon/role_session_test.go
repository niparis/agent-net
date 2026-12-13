package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

// roleSessionHarness starts a gateway and a Claude node with a temp HOME so
// role launch tests exercise the real sessionStart path in isolation. The state
// folder sits under HOME, which a session start requires of a folder it creates.
func roleSessionHarness(t *testing.T, cfg ...func(*Config)) (*testGateway, *claudeNode) {
	t.Helper()
	g := startGateway(t, t.TempDir(), "")
	n := startClaudeNodeWith(t, g, shortSet, func(c *Config) {
		state, err := filepath.EvalSymlinks(c.StateDir)
		if err != nil {
			t.Fatal(err)
		}
		c.StateDir = state
		for _, change := range cfg {
			change(c)
		}
	})
	t.Setenv("HOME", filepath.Dir(n.d.cfg.StateDir))
	t.Setenv("AGENT_NET_CLAUDE_SESSIONS_DIR", n.sessions)
	return g, n
}

func killRecordedClaude(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() {
		raw, _ := os.ReadFile(filepath.Join(dir, "fake-claude.json"))
		var rec fakeClaudeRecord
		if json.Unmarshal(raw, &rec) == nil && rec.Pgid > 1 {
			syscall.Kill(-rec.Pgid, syscall.SIGKILL)
		}
	})
}

func TestRoleClaudeSessionUsesLoginShellPATH(t *testing.T) {
	login := t.TempDir()
	_, n := roleSessionHarness(t, testLoginPATH(login))
	daemonPath := os.Getenv("PATH")
	t.Setenv("FAKE_CLAUDE_SERVICE_PATH", daemonPath)
	req := protocol.SessionStartRequest{Path: filepath.Join(n.d.cfg.StateDir, "path-role"), Create: true,
		Harness: "claude", Model: "claude-opus-5-5", MCPProfile: string(toolcatalog.RoleAgent), FirstMessage: "Check."}
	started, err := n.d.sessionStart(withLocalRoleLaunch(context.Background()), req)
	if err != nil {
		t.Fatal(err)
	}
	waitClaudeStart(t, n.d, started.ID)
	killRecordedClaude(t, req.Path)
	rec := readClaude(t, req.Path)
	if want := workerToolPATH(mergePATH(login, daemonPath)); rec.Env["PATH"] != want {
		t.Fatalf("PATH = %q, want %q", rec.Env["PATH"], want)
	}
}

func TestRoleSessionComposableClaudeOptions(t *testing.T) {
	_, n := roleSessionHarness(t)
	home, err := ownerHome()
	if err != nil {
		t.Fatal(err)
	}
	req := protocol.SessionStartRequest{
		Path:          filepath.Join(home, "composable-claude"),
		Create:        true,
		Harness:       "claude",
		Model:         "claude-opus-5-5",
		MCPProfile:    string(toolcatalog.RoleCTO),
		AutoMemoryOff: true,
		FullPower:     true,
		InitialPrompt: "You manage architecture decisions.",
		FirstMessage:  "Check the queue.",
		RoleSkills:    []string{"agent-net-setup"},
	}
	started, err := n.d.sessionStart(withLocalRoleLaunch(context.Background()), req)
	if err != nil {
		t.Fatal(err)
	}
	waitClaudeStart(t, n.d, started.ID)
	killRecordedClaude(t, req.Path)
	rec := readClaude(t, req.Path)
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
	if !strings.Contains(sysPrompt, req.InitialPrompt) || !strings.Contains(sysPrompt, "agent-net-setup") {
		t.Fatalf("--append-system-prompt = %q, want initial prompt and skill", sysPrompt)
	}
	if rec.Args[len(rec.Args)-1] != req.FirstMessage {
		t.Fatalf("last arg = %q, want %q", rec.Args[len(rec.Args)-1], req.FirstMessage)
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

// Swapping only the MCP profile to the agent profile removes the CTO's MCP
// server on each harness. The CTO keeps its own server, so the profile alone
// decides it.
func TestRoleSessionMCPProfileIsolation(t *testing.T) {
	ctx := context.Background()
	d := &Daemon{cfg: Config{Exe: "/bin/agent-net", SocketPath: "/run/agent-net.sock", StateDir: t.TempDir()}}
	cto := d.ctoRoleSpec(ctx)
	other := cto
	other.Name, other.MCPProfile, other.InitialPrompt = "ops", toolcatalog.RoleAgent, ""

	t.Run("claude", func(t *testing.T) {
		ctoLaunch := d.claudeStartSpec(cto.claudeStartInput())
		if !contains(claudeBackgroundArgs(ctoLaunch), "--strict-mcp-config") || !strings.Contains(ctoLaunch.Settings, "tool-decide") {
			t.Fatalf("CTO launch lost its profile: args=%q settings=%s", claudeBackgroundArgs(ctoLaunch), ctoLaunch.Settings)
		}
		launch := d.claudeStartSpec(other.claudeStartInput())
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
		// The agent profile takes the unattended role policy: the workspace
		// sandbox with network, and no CTO server.
		params := start("start_iso_ops", other)
		cfg = requireCodexRolePolicy(t, params)
		if _, hasMCP := cfg["mcp_servers"]; hasMCP {
			t.Fatalf("agent profile codex thread carries mcp_servers: %v", cfg)
		}
	})

	t.Run("opencode", func(t *testing.T) {
		ctoCfg := map[string]any{}
		d.applyOpenCodeRoleConfig(cto, ctoCfg)
		if _, ok := ctoCfg["mcp"]; !ok {
			t.Fatalf("CTO OpenCode config lost its MCP server: %v", ctoCfg)
		}
		otherCfg := map[string]any{}
		d.applyOpenCodeRoleConfig(other, otherCfg)
		if _, ok := otherCfg["mcp"]; ok {
			t.Fatalf("agent profile OpenCode config carries the CTO MCP server: %v", otherCfg)
		}
		agents, _ := otherCfg["agents"].(map[string]any)
		if _, ok := agents[string(toolcatalog.RoleCTO)]; ok || agents[other.Name] == nil {
			t.Fatalf("agent profile OpenCode agents = %v, want only %q", agents, other.Name)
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
