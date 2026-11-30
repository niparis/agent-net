package daemon

import (
	"context"
	"encoding/json"
	"os"
	"strings"

	"github.com/niparis/agent-net/internal/daemon/ctoskill"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

const ctoClaudeJobName = "agent-net-cto"

// claudeStartInput is everything one Claude start needs that is not fixed by
// the launcher. Owner starts, resumes, wakes and role starts all build their
// claudeBackground here.
type claudeStartInput struct {
	MCPProfile                                  toolcatalog.Role
	AutoMemoryOff                               bool
	FullPower                                   bool
	InitialPrompt                               string
	RoleSkills                                  []string
	Name, Resume, Model, Settings, FirstMessage string
	NonOwnerFirstMessage                        bool
}

// claudeStartSpec is the one builder of a Claude start. A role adds its
// settings, flags and MCP config from its launch options; a coding session has
// none.
func (d *Daemon) claudeStartSpec(_ context.Context, in claudeStartInput) claudeBackground {
	spec := claudeBackground{Name: in.Name, Settings: in.Settings, Resume: in.Resume, FirstMessage: in.FirstMessage, NonOwnerFirstMessage: in.NonOwnerFirstMessage}
	if in.Model != "" {
		spec.ModelArgs = []string{"--model", in.Model}
	}
	d.applyComposableClaudeRole(in, &spec)
	return spec
}

// applyComposableClaudeRole applies composable role launch options
// (AutoMemoryOff, FullPower, MCPProfile, InitialPrompt and RoleSkills) to a
// Claude launch spec without branching on a role's name.
func (d *Daemon) applyComposableClaudeRole(in claudeStartInput, spec *claudeBackground) {
	needSettings := in.AutoMemoryOff || in.FullPower || in.MCPProfile == toolcatalog.RoleCTO
	if needSettings {
		doc := map[string]any{}
		if strings.TrimSpace(spec.Settings) != "" {
			_ = json.Unmarshal([]byte(spec.Settings), &doc)
		}
		// autoMemoryEnabled false turns Claude Code's auto memory off for this
		// launch only.
		if in.AutoMemoryOff {
			doc["autoMemoryEnabled"] = false
		}
		if in.FullPower {
			doc["crossSessionInbound"] = "accept"
		}
		if in.MCPProfile == toolcatalog.RoleCTO {
			// The tool-decide hook lets the session run the cto_op ops its
			// scopes allow at once. Its message tool is allowed, so Claude
			// Code's auto-mode check does not block it.
			hook := map[string]any{"type": "command", "command": shellQuote(d.cfg.Exe) + " tool-decide"}
			doc["hooks"] = map[string]any{"PreToolUse": []any{map[string]any{"matcher": ctoHookMatcher, "hooks": []any{hook}}}}
			doc["permissions"] = map[string]any{"allow": []string{"mcp__agent-net-cto__agent_message_send"}}
			// CLAUDE_CODE_DISABLE_MOUSE is read inside the session, from its
			// settings env and from the environment of Claude's background
			// service. The command that starts the job and the attach client
			// are ignored, so "0" here is the only way to keep the wheel
			// working for a long reply whatever started the service. See
			// docs/decisions/0128-cto-keeps-mouse-tracking-on.md.
			doc["env"] = map[string]string{
				"AGENT_NET_CTO":             "1",
				"AGENT_NET_SOCKET":          d.cfg.SocketPath,
				"AGENT_NET_WORKER":          "",
				"CLAUDE_CODE_DISABLE_MOUSE": "0",
				"DISABLE_AUTOUPDATER":       "1",
			}
		}
		if encoded, err := json.Marshal(doc); err == nil {
			spec.Settings = string(encoded)
		}
	}
	// The prompt is appended, never a replacement: --system-prompt would drop
	// Claude Code's default prompt and with it the built-in tool guidance,
	// which a full-power role needs (decision 0157).
	if block := roleInstructionsBlock(in.InitialPrompt, in.RoleSkills); block != "" {
		spec.Flags = append(spec.Flags, "--append-system-prompt", block)
	}
	if in.MCPProfile == toolcatalog.RoleCTO {
		// --strict-mcp-config keeps the role's identity: its one agent-net
		// server is cto-mcp, never the owner's ordinary agent-net server.
		mcp, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{ctoClaudeJobName: map[string]any{"command": d.cfg.Exe, "args": []string{"cto-mcp"}}}})
		spec.Flags = append(spec.Flags, "--mcp-config", string(mcp), "--strict-mcp-config")
		// Every session that Claude's service starts later inherits the
		// environment of the first launch: do not hand it a variable that
		// turns the wheel off.
		spec.DropEnv = append(spec.DropEnv, "CLAUDE_CODE_DISABLE_MOUSE")
	}
	for _, s := range in.RoleSkills {
		if s == ctoskill.Name {
			// The CTO's built-in skill is written under the state folder, not
			// read from the archive: Claude takes the whole local folder.
			if dir, err := d.ctoSkillFolder(); err == nil {
				spec.Flags = append(spec.Flags, "--plugin-dir", dir)
			} else {
				d.Logf("cto skill %s: %v", ctoskill.Name, err)
			}
			continue
		}
		if info, err := os.Stat(s); err == nil && info.IsDir() {
			spec.Flags = append(spec.Flags, "--plugin-dir", s)
		}
	}
}

// ctoHookMatcher is the CTO's cto_op tool as Claude Code names it:
// mcp__<server>__<tool>. The server is the CTO's own MCP server.
const ctoHookMatcher = "mcp__" + ctoClaudeJobName + "__cto_op"
