package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/daemon/ctoskill"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

// The CTO is an ordinary Claude start with a role. The one builder
// (claudeStartSpec) applies the role's name, flags, prompt, MCP config and
// settings; a coding session gets none of them.
func TestClaudeStartSpecAppliesTheCTORole(t *testing.T) {
	d := &Daemon{cfg: Config{Exe: "/bin/agent-net", SocketPath: "/run/agent-net.sock", StateDir: t.TempDir()}}
	coding := d.claudeStartSpec(context.Background(), claudeStartInput{Name: "shop", Model: "haiku", FirstMessage: "hi"})
	if len(coding.Flags) != 0 || coding.Name != "shop" || strings.Join(coding.ModelArgs, " ") != "--model haiku" || coding.FirstMessage != "hi" {
		t.Fatalf("coding spec: %+v", coding)
	}
	in := d.ctoClaudeStartInput(context.Background())
	in.Resume, in.Model = "n1", "opus"
	cto := d.claudeStartSpec(context.Background(), in)
	args := claudeBackgroundArgs(cto)
	for flag, want := range map[string]string{"--name": "agent-net-cto", "--resume": "n1", "--model": "opus"} {
		if got := argValue(args, flag); got != want || !contains(args, flag) {
			t.Errorf("%s = %q (present %v), want %q in %q", flag, got, contains(args, flag), want, args)
		}
	}
	// The CTO's prompt is appended, so Claude Code's default prompt stays: auto
	// memory and the built-in tool guidance are in the CTO's context as in any
	// coding session (decision 0157). --system-prompt would replace all of it.
	if !contains(args, "--strict-mcp-config") || !strings.Contains(argValue(args, "--append-system-prompt"), "You are the CTO") {
		t.Errorf("role flags missing: %q", args)
	}
	if contains(args, "--system-prompt") {
		t.Errorf("the CTO must keep Claude Code's default system prompt: %q", args)
	}
	var mcp struct {
		Servers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(argValue(args, "--mcp-config")), &mcp); err != nil || mcp.Servers["agent-net-cto"].Command != "/bin/agent-net" || strings.Join(mcp.Servers["agent-net-cto"].Args, " ") != "cto-mcp" {
		t.Errorf("mcp config %q: %v", argValue(args, "--mcp-config"), err)
	}
	// The owner's decision of 2026-11-13: the CTO's memory is gateway notes
	// only, so Claude Code's auto memory is off for its launch and for no other.
	if !strings.Contains(cto.Settings, `"autoMemoryEnabled":false`) || strings.Contains(coding.Settings, "autoMemoryEnabled") {
		t.Errorf("auto memory must be off for the CTO launch only: cto %s, coding %q", cto.Settings, coding.Settings)
	}
	if !strings.Contains(cto.Settings, `"AGENT_NET_CTO":"1"`) || !strings.Contains(cto.Settings, "mcp__agent-net-cto__agent_message_send") {
		t.Errorf("role settings: %s", cto.Settings)
	}
	// Full power (decision 0157): built-in tools and the owner's own Claude
	// settings, hooks included.
	for _, flag := range []string{"--tools", "--setting-sources", "--disallowedTools"} {
		if contains(args, flag) {
			t.Errorf("the CTO role must not pass %s: %q", flag, args)
		}
	}
	if strings.Contains(cto.Settings, "disableAllHooks") {
		t.Errorf("the CTO's hooks are off: %s", cto.Settings)
	}
	if len(cto.DropEnv) != 1 || cto.DropEnv[0] != "CLAUDE_CODE_DISABLE_MOUSE" {
		t.Errorf("the CTO must not inherit a mouse switch: %v", cto.DropEnv)
	}
}

// The CTO's launch settings carry its PreToolUse hook on cto_op. It runs
// agent-net tool-decide, the same hook as every session, which allows the ops
// the CTO's scopes cover and never the owner-only list.
func TestCTORoleCarriesItsHook(t *testing.T) {
	d := &Daemon{cfg: Config{Exe: "/opt/agent net/agent-net", SocketPath: "/run/agent-net.sock", StateDir: t.TempDir()}}
	cto := d.claudeStartSpec(context.Background(), d.ctoClaudeStartInput(context.Background()))
	var launch struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(cto.Settings), &launch); err != nil {
		t.Fatal(err)
	}
	pre := launch.Hooks["PreToolUse"]
	if len(pre) != 1 || pre[0].Matcher != "mcp__agent-net-cto__cto_op" || len(pre[0].Hooks) != 1 || pre[0].Hooks[0].Type != "command" || pre[0].Hooks[0].Command != "'/opt/agent net/agent-net' tool-decide" {
		t.Fatalf("PreToolUse hooks = %+v in %s", pre, cto.Settings)
	}
	coding := d.claudeStartSpec(context.Background(), claudeStartInput{Name: "shop"})
	if strings.Contains(coding.Settings, "tool-decide") {
		t.Fatalf("a coding session got the CTO hook: %s", coding.Settings)
	}
}

// The CTO is a roleSpec (decision 0203): its Claude launch comes from
// ctoRoleSpec through the composable role path, byte for byte the launch the
// CTO-only builder made before.
func TestCTORoleSpecDrivesTheClaudeLaunch(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir()
	d := &Daemon{cfg: Config{Exe: "/bin/agent-net", SocketPath: "/run/agent-net.sock", StateDir: state}}
	spec := d.ctoRoleSpec(ctx)
	prompt := d.ctoSystemPrompt(ctx)
	if spec.Name != protocol.RoleCTO || spec.errorLabel() != "the CTO" || spec.logPrefix() != "cto" || spec.MCPProfile != toolcatalog.RoleCTO ||
		!spec.AutoMemoryOff || !spec.FullPower || spec.InitialPrompt != prompt || spec.Pick == nil || spec.Folder == nil || spec.Folder() != filepath.Join(state, "cto") {
		t.Fatalf("ctoRoleSpec = %+v", spec)
	}

	in := d.ctoClaudeStartInput(ctx)
	in.Resume, in.Model = "n1", "opus"
	got := d.claudeStartSpec(ctx, in)
	wantFlags := []string{"--append-system-prompt", roleInstructionsBlock(prompt, []string{ctoskill.Name}),
		"--mcp-config", `{"mcpServers":{"agent-net-cto":{"args":["cto-mcp"],"command":"/bin/agent-net"}}}`, "--strict-mcp-config",
		"--plugin-dir", filepath.Join(state, ctoSkillDir)}
	wantSettings := `{"autoMemoryEnabled":false,"crossSessionInbound":"accept",` +
		`"env":{"AGENT_NET_CTO":"1","AGENT_NET_SOCKET":"/run/agent-net.sock","AGENT_NET_WORKER":"","CLAUDE_CODE_DISABLE_MOUSE":"0","DISABLE_AUTOUPDATER":"1"},` +
		`"hooks":{"PreToolUse":[{"hooks":[{"command":"/bin/agent-net tool-decide","type":"command"}],"matcher":"mcp__agent-net-cto__cto_op"}]},` +
		`"permissions":{"allow":["mcp__agent-net-cto__agent_message_send"]}}`
	if got.Name != ctoClaudeJobName || got.Resume != "n1" || !slices.Equal(got.ModelArgs, []string{"--model", "opus"}) {
		t.Errorf("name, resume and model = %q %q %v", got.Name, got.Resume, got.ModelArgs)
	}
	if !slices.Equal(got.Flags, wantFlags) {
		t.Errorf("flags = %q\nwant %q", got.Flags, wantFlags)
	}
	if got.Settings != wantSettings {
		t.Errorf("settings = %s\nwant %s", got.Settings, wantSettings)
	}
	if !slices.Equal(got.DropEnv, []string{"CLAUDE_CODE_DISABLE_MOUSE"}) {
		t.Errorf("drop env = %v", got.DropEnv)
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// No code outside the one start path may launch the CTO: it has no launcher
// of its own for either harness (decision 0156). Its Claude job starts on the
// shared role engine (decision 0203, part 2C.6), so the CTO's own files never
// launch Claude.
func TestNoPrivateCTOLauncher(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	banned := []string{"func (d *Daemon) startClaudeCTO", "func (d *Daemon) startClaudeCTOOnce", "func (d *Daemon) startCTOLocked", "func (d *Daemon) applyCTOClaudeRole",
		"func (d *Daemon) startClaudeRole(", "func (d *Daemon) startClaudeRoleWith(", "func (d *Daemon) startClaudeRoleOnce(", "func (d *Daemon) bindClaudeCTO(", "func (d *Daemon) checkClaudeCTOCapabilities(", "func findClaudeCTOBg(",
		"func (d *Daemon) spawnCodexCTO(", "func (d *Daemon) waitCodexCTO(", "func (d *Daemon) detachCodexCTOLocked(", "func (d *Daemon) stopCodexCTO(", "func (d *Daemon) loadCodexCTOThread(",
		"func (d *Daemon) ctoConfigData(", "func (d *Daemon) startOpenCodeRole(", "func (d *Daemon) detachOpenCodeCTOLocked(", "func (d *Daemon) stopOpenCodeCTO(", ".startOpenCodeRole("}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			for _, b := range banned {
				if strings.Contains(line, b) {
					t.Errorf("%s:%d has a private launcher (%s); the CTO starts through the shared start", f, i+1, b)
				}
			}
			// A private `opencode serve` for a session runs only through
			// serveOpenCodePrivate. The cleanup of a worker's data starts a
			// throwaway server that only deletes one session; it starts none.
			if strings.Contains(line, `"serve", "--hostname"`) && f != "worker_session_cleanup.go" && !strings.Contains(string(raw), "serveOpenCodePrivate(") {
				t.Errorf("%s:%d starts opencode serve outside serveOpenCodePrivate", f, i+1)
			}
			if (strings.HasPrefix(f, "cto") || f == "delivery_confirm.go") && (strings.Contains(line, ".startBackground(") || strings.Contains(line, ".launchLocalRoleClaude(")) {
				t.Errorf("%s:%d launches the CTO's Claude outside the role engine", f, i+1)
			}
			// The CTO's Codex and OpenCode servers start only on the shared
			// role engine (decision 0203, part 2C.7), so the CTO's files and
			// its OpenCode delivery never start a process of their own.
			if strings.HasPrefix(f, "cto") || f == "delivery_opencode.go" {
				for _, launch := range []string{"exec.Command(", `"app-server"`, ".serveOpenCodePrivate(", ".launchLocalRoleCodex(", ".launchLocalRoleOpenCode(", "dialCodexWS("} {
					if strings.Contains(line, launch) {
						t.Errorf("%s:%d starts a private CTO server outside the role engine (%s)", f, i+1, launch)
					}
				}
			}
			if f != "claude_background.go" && f != "worker_claude.go" && strings.Contains(line, "runClaudeBackground(") {
				t.Errorf("%s:%d launches Claude outside startBackground", f, i+1)
			}
		}
	}
}
