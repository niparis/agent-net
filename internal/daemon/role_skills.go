package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/niparis/agent-net/internal/daemon/ctoskill"
)

// roleSkillRoot is the folder that holds one folder per local skill of a
// role, or "" when the role has none. The CTO's built-in skill is the only
// skill agent-net writes itself, so only its name is answered here; other
// role skills are paths the role wrote and are passed to Claude as they are.
func (d *Daemon) roleSkillRoot(skills []string) string {
	if !slices.Contains(skills, ctoskill.Name) {
		return ""
	}
	dir, err := d.ctoSkillFolder()
	if err != nil {
		d.Logf("cto skill %s: %v", ctoskill.Name, err)
		return ""
	}
	return filepath.Join(dir, "skills")
}

// openCodeSkillsEnv is OpenCode's per-process config with a root of skill
// folders. It merges with a config the launcher already passes, and adds to the
// owner's own skill folders: OpenCode does not replace them (decision 0169,
// task 4). An empty root leaves the config as it was.
func openCodeSkillsEnv(existing, root string) (string, error) {
	if root == "" {
		return existing, nil
	}
	cfg := map[string]any{}
	if existing != "" {
		if err := json.Unmarshal([]byte(existing), &cfg); err != nil {
			return "", fmt.Errorf("existing OpenCode config is not JSON: %w", err)
		}
	}
	cfg["skills"] = []string{root}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// openCodeRoleSkillsConfig is openCodeSkillsEnv for one role launch: the merged
// config to hand the process, or the config it already had when the role has
// no local skill folder.
func (d *Daemon) openCodeRoleSkillsConfig(skills []string, existing string) string {
	root := d.roleSkillRoot(skills)
	if root == "" {
		return existing
	}
	cfg, err := openCodeSkillsEnv(existing, root)
	if err != nil {
		d.Logf("skills: no OpenCode skill folder for the role: %v", err)
		return existing
	}
	return cfg
}

// codexSkillServer is a Codex app server the daemon drives.
type codexSkillServer interface {
	call(ctx context.Context, method string, params any) (json.RawMessage, error)
}

// setCodexSkillRoots tells a Codex app server where a role's local skills are.
// Codex has no flag for skills: the running server takes the roots and picks
// up a change live (decision 0169, task 4). A failure costs only the skills.
func (d *Daemon) setCodexSkillRoots(ctx context.Context, cc codexSkillServer, skills []string) {
	root := d.roleSkillRoot(skills)
	if root == "" || cc == nil {
		return
	}
	if _, err := cc.call(ctx, "skills/extraRoots/set", map[string]any{"extraRoots": []string{root}}); err != nil {
		d.Logf("skills: Codex did not take the role's skill folder: %v", err)
	}
}
