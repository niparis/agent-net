package daemon

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCTOOwnerConfig(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("OPENCODE_CONFIG", "")
	owner := filepath.Join(root, "opencode")
	if err := os.MkdirAll(filepath.Join(owner, "plugins"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(owner, "opencode.jsonc"), []byte(`{ // owner config
 "provider": {"openai": {"options": {"x": true,},},}, "plugin": ["auth-plugin", "file:///tmp/agent-net.ts",], "model": "openai/test", "mcp": {"bad": {}}, "agent": {"bad": {}}, "permission": "allow", }`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"auth.ts", "agent-net.ts"} {
		if err := os.WriteFile(filepath.Join(owner, "plugins", name), []byte("plugin"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	dst := filepath.Join(t.TempDir(), "config")
	cfg, err := ctoOwnerConfig(dst)
	if err != nil {
		t.Fatal(err)
	}
	if cfg["provider"] == nil || cfg["model"] != "openai/test" {
		t.Fatalf("missing owner settings: %#v", cfg)
	}
	for _, k := range []string{"mcp", "agent", "permission", "plugin", "plugins"} {
		if _, ok := cfg[k]; ok {
			t.Errorf("retained %s", k)
		}
	}
	if _, err := os.Stat(filepath.Join(dst, "opencode", "plugins")); !os.IsNotExist(err) {
		t.Fatal("owner plugins copied")
	}
}

func TestCTOBrokenOwnerConfig(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("OPENCODE_CONFIG", filepath.Join(root, "bad.json"))
	if err := os.WriteFile(filepath.Join(root, "bad.json"), []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ctoOwnerConfig(filepath.Join(root, "private")); err == nil {
		t.Fatal("expected invalid config error")
	}
}

func TestCTOConfigFallback(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("OPENCODE_CONFIG", filepath.Join(root, "bad.json"))
	if err := os.WriteFile(filepath.Join(root, "bad.json"), []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	d := &Daemon{log: log.New(&logs, "", 0)}
	data, err := ctoTestConfigData(d, filepath.Join(root, "private"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	agents := cfg["agents"].(map[string]any)
	if agents["cto"] == nil {
		t.Fatal("missing CTO agent")
	}
	mcp := cfg["mcp"].(map[string]any)["servers"].(map[string]any)
	if mcp["agent-net-cto"] == nil || len(cfg) != 2 {
		t.Fatalf("unexpected fallback: %s", data)
	}
	if strings.Count(logs.String(), "\n") != 1 || !strings.Contains(logs.String(), "using private defaults") {
		t.Fatalf("log: %q", logs.String())
	}
}

// The CTO agent has no built-in deny rules (decision 0157) and allows its
// own MCP server without a prompt.
func TestCTOConfigHasFullTools(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("OPENCODE_CONFIG", "")
	d := &Daemon{log: log.New(&bytes.Buffer{}, "", 0)}
	raw, err := ctoTestConfigData(d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Agents map[string]struct {
			Disable     bool
			Permissions []struct{ Action, Resource, Effect string }
		}
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Agents["general"]; ok {
		t.Error("the general subagent is still configured")
	}
	rules := cfg.Agents["cto"].Permissions
	// The tools rule, then the two read rules for env files (decision 0171).
	want := []struct{ Action, Resource, Effect string }{
		{"agent-net-cto_*", "*", "allow"},
		{"read", "*.env", "allow"},
		{"read", "*.env.*", "allow"},
	}
	if len(rules) != len(want) {
		t.Fatalf("cto rules = %+v", rules)
	}
	for i, w := range want {
		if rules[i] != w {
			t.Errorf("cto rule %d = %+v, want %+v", i, rules[i], w)
		}
	}
}

// CTO OpenCode private server config (openCodeRoleConfigData) and shared OpenCode role
// launch helpers derive the agent name, permissions, system prompt and CTO MCP
// server from roleSpec without duplicating config.
func TestCTOOpenCodeConfigMatchesSharedRoleHelpers(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("OPENCODE_CONFIG", "")
	d := &Daemon{
		cfg: Config{Exe: "/bin/agent-net", SocketPath: "/run/agent-net.sock", StateDir: t.TempDir()},
		log: log.New(&bytes.Buffer{}, "", 0),
	}
	spec := d.ctoOpenCodeRoleSpec()
	agentName := openCodeRoleAgentName(spec.MCPProfile, spec.Name)
	if agentName != "cto" {
		t.Fatalf("openCodeRoleAgentName = %q, want cto", agentName)
	}
	raw, err := ctoTestConfigData(d, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Agents map[string]struct {
			Mode        string          `json:"mode"`
			Description string          `json:"description"`
			System      string          `json:"system"`
			Permissions []ctoPermission `json:"permissions"`
		} `json:"agents"`
		MCP struct {
			Servers map[string]struct {
				Type        string            `json:"type"`
				Command     []string          `json:"command"`
				Environment map[string]string `json:"environment"`
			} `json:"servers"`
		} `json:"mcp"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	agent, ok := cfg.Agents[agentName]
	if !ok {
		t.Fatalf("missing agent %q in %s", agentName, raw)
	}
	if agent.Mode != "primary" || agent.System != roleInstructionsBlock(spec.InitialPrompt, spec.Skills) {
		t.Fatalf("agent mode/system mismatch: mode=%q system_len=%d", agent.Mode, len(agent.System))
	}
	wantPerms := openCodeRoleAgentPermissions(spec.MCPProfile, spec.FullPower)
	if len(agent.Permissions) != len(wantPerms) {
		t.Fatalf("permissions = %+v, want %+v", agent.Permissions, wantPerms)
	}
	for i := range wantPerms {
		if agent.Permissions[i] != wantPerms[i] {
			t.Errorf("permission[%d] = %+v, want %+v", i, agent.Permissions[i], wantPerms[i])
		}
	}
	wantMCP := d.ctoProfileOpenCodeMCP()
	gotMCP, ok := cfg.MCP.Servers[ctoOpenCodeMCPName]
	if !ok {
		t.Fatalf("missing MCP server %q in %s", ctoOpenCodeMCPName, raw)
	}
	wantCmd := wantMCP["command"].([]string)
	wantEnv := wantMCP["environment"].(map[string]string)
	if gotMCP.Type != wantMCP["type"] || len(gotMCP.Command) != len(wantCmd) || gotMCP.Command[0] != wantCmd[0] || gotMCP.Command[1] != wantCmd[1] || gotMCP.Environment["AGENT_NET_SOCKET"] != wantEnv["AGENT_NET_SOCKET"] {
		t.Fatalf("mcp server = %+v, want %+v", gotMCP, wantMCP)
	}
	// A non-CTO full-power role derives the same allow-all rule as startOwnerOpenCode.
	unattended := openCodeUnattendedPermissions()
	otherFullPower := openCodeRoleAgentPermissions("agent", true)
	if len(unattended) != 1 || len(otherFullPower) != 1 || unattended[0] != otherFullPower[0] || unattended[0] != (ctoPermission{Action: "*", Resource: "*", Effect: "allow"}) {
		t.Fatalf("unattended=%+v otherFullPower=%+v", unattended, otherFullPower)
	}
}

// ctoTestConfigData is the project configuration of the CTO's private
// OpenCode server, as its launch writes it.
func ctoTestConfigData(d *Daemon, config string) ([]byte, error) {
	s := d.ctoOpenCodeServer()
	return d.openCodeRoleConfigData(s.Spec(), s.Label, config)
}
