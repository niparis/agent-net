package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/niparis/agent-net/internal/daemon/ctoskill"
)

// The CTO's own skill is a file in the folder its harness reads its own skills
// from. No gateway holds it.
func TestCTOSkillIsWrittenIntoTheHarnessFolder(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	d := &Daemon{cfg: Config{StateDir: state}}
	if err := d.writeCTOSkill("claude"); err != nil {
		t.Fatal(err)
	}
	dir, _ := ctoSkillDir(state, "claude")
	for _, name := range ctoskill.Names {
		body, err := os.ReadFile(filepath.Join(dir, name))
		want, _ := ctoskill.File(name)
		if err != nil || string(body) != string(want) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// A harness the CTO cannot run on gets no folder.
	if err := d.writeCTOSkill("pi"); err != nil {
		t.Fatal(err)
	}
	if dir, ok := ctoSkillDir(state, "pi"); ok {
		t.Fatalf("a Pi CTO folder at %s", dir)
	}
}

// The CTO's Codex server reads a root of skill folders, so the skill is
// written under that root.
func TestCTOCodexSkillRootHoldsTheSkill(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	d := &Daemon{cfg: Config{StateDir: state}}
	if err := d.writeCTOSkill("codex"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ctoCodexSkillRoot(state), ctoskill.Name, "SKILL.md")); err != nil {
		t.Fatal(err)
	}
}
