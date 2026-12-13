package daemon

import (
	"context"
	"path/filepath"

	"github.com/niparis/agent-net/internal/daemon/ctoskill"
)

// The CTO's own skill, agent-net-setup, is carried in the daemon's binary and
// written into the folder the CTO's harness reads its own skills from. The
// gateway keeps no skill store, so this is how a CTO gets the skill, as a
// normal session gets the skills of its machine.

// ctoSkillDir is the folder one CTO harness loads the setup skill from. A
// Claude CTO runs in <state>/cto/claude and the private OpenCode server runs
// in <state>/cto; both read a project skill under .claude/skills from their
// working folder. A Codex CTO's private server gets the parent folder as an
// extra skills root.
func ctoSkillDir(stateDir, harness string) (string, bool) {
	switch harness {
	case "claude":
		return filepath.Join(stateDir, "cto", "claude", ".claude", "skills", ctoskill.Name), true
	case "opencode":
		return filepath.Join(stateDir, "cto", ".claude", "skills", ctoskill.Name), true
	case "codex":
		return filepath.Join(ctoCodexSkillRoot(stateDir), ctoskill.Name), true
	}
	return "", false
}

// ctoCodexSkillRoot is the folder of skill folders the CTO's Codex server
// reads. Codex takes roots, not a plugin folder.
func ctoCodexSkillRoot(stateDir string) string {
	return filepath.Join(stateDir, "cto", "codex", "skills")
}

// writeCTOSkill prepares the CTO's own skill for one harness. It does nothing
// for a harness whose CTO needs no folder.
func (d *Daemon) writeCTOSkill(harness string) error {
	dir, ok := ctoSkillDir(d.cfg.StateDir, harness)
	if !ok {
		return nil
	}
	return ctoskill.Write(dir)
}

// prepareCTOSkillForStart writes the skill into the folder of the CTO start
// that is about to launch. A failure costs only the skill for that start: the
// start goes on without it.
func (d *Daemon) prepareCTOSkillForStart(harness string) {
	if err := d.writeCTOSkill(harness); err != nil {
		d.Logf("cto skill %s: %v", ctoskill.Name, err)
	}
}

// setCTOSkillRoot tells the CTO's Codex server where its skill folders are. A
// failure costs only the skill for this start.
func (d *Daemon) setCTOSkillRoot(ctx context.Context, rpc *codexRPC) {
	if rpc == nil {
		return
	}
	if _, err := rpc.call(ctx, "skills/extraRoots/set", map[string]any{"extraRoots": []string{ctoCodexSkillRoot(d.cfg.StateDir)}}); err != nil {
		d.Logf("cto skill %s: Codex did not take its skills root: %v", ctoskill.Name, err)
	}
}
