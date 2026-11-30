package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/daemon/ctoskill"
)

func ctoSkillDaemon(t *testing.T) *Daemon {
	t.Helper()
	return &Daemon{cfg: Config{StateDir: t.TempDir()}}
}

// The CTO's skill is written under the state folder in Claude Code's plugin
// form, with the embedded files as they are. No gateway is involved.
func TestCTOSkillIsWrittenLocally(t *testing.T) {
	d := ctoSkillDaemon(t)
	if err := d.ensureCTOSkill(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(d.cfg.StateDir, ctoSkillDir)
	for _, name := range ctoskill.Names {
		got, err := os.ReadFile(filepath.Join(dir, "skills", ctoskill.Name, name))
		want, _ := ctoskill.File(name)
		if err != nil || string(got) != string(want) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	var plugin struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	raw, err := os.ReadFile(filepath.Join(dir, ".claude-plugin", "plugin.json"))
	if err != nil || json.Unmarshal(raw, &plugin) != nil || plugin.Name == "" || plugin.Version == "" {
		t.Fatalf("plugin.json: %v %s", err, raw)
	}
}

// A second ensure leaves the files alone, so a CTO start does not churn the
// folder.
func TestCTOSkillFolderWritesOnlyChanges(t *testing.T) {
	d := ctoSkillDaemon(t)
	if err := d.ensureCTOSkill(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(d.cfg.StateDir, ctoSkillDir)
	old := time.Unix(1000, 0)
	files := []string{
		filepath.Join(dir, "skills", ctoskill.Name, "SKILL.md"),
		filepath.Join(dir, ".claude-plugin", "plugin.json"),
	}
	for _, file := range files {
		if err := os.Chtimes(file, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.ensureCTOSkill(); err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		info, err := os.Stat(file)
		if err != nil || !info.ModTime().Equal(old) {
			t.Fatalf("%s was rewritten: %v %v", file, err, info)
		}
	}
}

// The copies that earlier builds wrote into the CTO's harness folders are gone
// after an ensure, and an ensure does not write them again.
func TestCTOSkillOldHarnessCopiesAreRemoved(t *testing.T) {
	d := ctoSkillDaemon(t)
	old := []string{
		filepath.Join(d.cfg.StateDir, "cto", "claude", ".claude", "skills", ctoskill.Name),
		filepath.Join(d.cfg.StateDir, "cto", ".claude", "skills", ctoskill.Name),
	}
	for _, dir := range old {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.ensureCTOSkill(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range old {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("old copy %s is still there: %v", dir, err)
		}
	}
}

// skillRootRecorder is a Codex app server that records the roots it is given.
type skillRootRecorder struct {
	method string
	params any
}

func (r *skillRootRecorder) call(_ context.Context, method string, params any) (json.RawMessage, error) {
	r.method, r.params = method, params
	return json.RawMessage(`{}`), nil
}

// Every CTO harness takes the same local skill folder: Claude as one plugin
// folder, OpenCode and Codex as a root of skill folders. None of them reads the
// archive.
func TestCTOSkillReachesEveryHarnessFromTheLocalFolder(t *testing.T) {
	d := ctoSkillDaemon(t)
	ctx := context.Background()
	spec := d.ctoOpenCodeRoleSpec()
	want := filepath.Join(d.cfg.StateDir, ctoSkillDir)
	if spec.Skills == nil || spec.Skills[0] != ctoskill.Name {
		t.Fatalf("CTO role skills %v", spec.Skills)
	}

	claude := d.claudeStartSpec(ctx, spec.claudeStartInput())
	if got := argValue(claude.Flags, "--plugin-dir"); got != want {
		t.Fatalf("Claude plugin folder %q, want %q", got, want)
	}

	var cfg struct {
		Skills []string `json:"skills"`
	}
	if err := json.Unmarshal([]byte(d.openCodeRoleSkillsConfig(spec.Skills, "")), &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Skills) != 1 || cfg.Skills[0] != filepath.Join(want, "skills") {
		t.Fatalf("OpenCode skills %v, want %s", cfg.Skills, filepath.Join(want, "skills"))
	}

	rec := &skillRootRecorder{}
	d.setCodexSkillRoots(ctx, rec, spec.Skills)
	roots, _ := rec.params.(map[string]any)["extraRoots"].([]string)
	if rec.method != "skills/extraRoots/set" || len(roots) != 1 || roots[0] != filepath.Join(want, "skills") {
		t.Fatalf("Codex roots %v %v", rec.method, rec.params)
	}
	skill := filepath.Join(want, "skills", ctoskill.Name, "SKILL.md")
	if _, err := os.Stat(skill); err != nil {
		t.Fatalf("the skill is not in the folder the harnesses got: %v", err)
	}
}

// A role without the CTO's built-in skill gets no local folder from it.
func TestRoleWithoutCTOSkillGetsNoLocalFolder(t *testing.T) {
	d := ctoSkillDaemon(t)
	ctx := context.Background()
	skills := []string{"grill-me"}
	if root := d.roleSkillRoot(skills); root != "" {
		t.Fatalf("root %q for a role without the CTO skill", root)
	}
	if got := d.openCodeRoleSkillsConfig(skills, `{"theme":"dark"}`); got != `{"theme":"dark"}` {
		t.Fatalf("OpenCode config %q", got)
	}
	rec := &skillRootRecorder{}
	d.setCodexSkillRoots(ctx, rec, skills)
	if rec.method != "" {
		t.Fatalf("Codex was given roots %v", rec.params)
	}
}
