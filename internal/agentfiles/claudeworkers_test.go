package agentfiles

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	agentnetworkers "github.com/niparis/agent-net/plugins/claude/agent-net-workers"
)

// treeState records every file and link below root, so a test can name the
// paths a sync changed instead of trusting a list of files it knows about.
func treeState(t *testing.T, root string) map[string]string {
	t.Helper()
	state := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			state[path] = "link:" + target
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		state[path] = "file:" + string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func TestClaudeWorkersMarketplaceContent(t *testing.T) {
	fakeHome(t)
	b, err := os.ReadFile(filepath.Join(ClaudeWorkersDir(), ".claude-plugin", "marketplace.json"))
	if err == nil {
		t.Fatalf("a marketplace exists before setup wrote one: %s", b)
	}
	if _, err := WriteClaudeWorkers(); err != nil {
		t.Fatal(err)
	}
	b, err = os.ReadFile(filepath.Join(ClaudeWorkersDir(), ".claude-plugin", "marketplace.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Name    string `json:"name"`
		Plugins []struct {
			Name   string `json:"name"`
			Source string `json:"source"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("marketplace.json: %v", err)
	}
	if m.Name != "agent-net" || len(m.Plugins) != 1 ||
		m.Plugins[0].Name != "agent-net-workers" || m.Plugins[0].Source != "./agent-net-workers" {
		t.Errorf("marketplace.json: %+v", m)
	}
}

func TestWriteClaudeWorkersWritesTheEmbeddedFiles(t *testing.T) {
	fakeHome(t)
	changed, err := WriteClaudeWorkers()
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Error("the first write says unchanged")
	}
	files, err := claudeWorkersFiles(agentnetworkers.Files())
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(ClaudeWorkersDir(), filepath.FromSlash(name)))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if name != "agent-net-workers/hooks/register.tsx" && string(got) != string(want) {
			t.Errorf("%s is not the embedded file", name)
		}
	}
	register, err := os.ReadFile(filepath.Join(ClaudeWorkersPluginDir(), "hooks", "register.tsx"))
	exe, _ := os.Executable()
	encoded, _ := json.Marshal(exe)
	if err != nil || !strings.Contains(string(register), strings.ReplaceAll(string(encoded), `"`, `\"`)) {
		t.Errorf("register does not contain the executable: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ClaudeWorkersPluginDir(), "hooks", "register.test.tsx")); err == nil {
		t.Error("the test file was written")
	}
}

func TestWriteClaudeWorkersVersionTracksPluginFiles(t *testing.T) {
	fakeHome(t)
	originalRegister := append([]byte(nil), agentnetworkers.Register...)
	t.Cleanup(func() { agentnetworkers.Register = originalRegister })

	writeWithRegister := func(register string) string {
		t.Helper()
		agentnetworkers.Register = []byte(register)
		if _, err := WriteClaudeWorkers(); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(ClaudeWorkersPluginDir(), ".claude-plugin", "plugin.json"))
		if err != nil {
			t.Fatal(err)
		}
		var manifest struct {
			Version string `json:"version"`
		}
		if err := json.Unmarshal(b, &manifest); err != nil {
			t.Fatal(err)
		}
		return manifest.Version
	}

	first := writeWithRegister("first register content")
	second := writeWithRegister("second register content")
	firstAgain := writeWithRegister("first register content")
	if first == "0.1.0" || second == "0.1.0" {
		t.Fatalf("written plugin version did not include a content hash: first=%q second=%q", first, second)
	}
	if first == second {
		t.Fatalf("different plugin contents have the same version %q", first)
	}
	if first != firstAgain {
		t.Fatalf("same plugin contents have different versions %q and %q", first, firstAgain)
	}
}

// An upgrade rewrites the folder, so a session reloads the mod of this binary.
func TestSyncClaudeWorkersRefreshesAnOldCopy(t *testing.T) {
	fakeHome(t)
	if rs := Sync(); byName(rs)["claude workers mod"].Changed {
		t.Fatal("sync wrote a marketplace before setup made one")
	}
	if _, err := os.Stat(ClaudeWorkersDir()); err == nil {
		t.Fatal("sync created the marketplace folder")
	}
	if _, err := WriteClaudeWorkers(); err != nil {
		t.Fatal(err)
	}
	write(t, ClaudeWorkersStatePath(), `{"asked":true,"installed":true}`)
	wantRegister := read(t, filepath.Join(ClaudeWorkersPluginDir(), "hooks", "register.tsx"))
	write(t, filepath.Join(ClaudeWorkersPluginDir(), "hooks", "register.tsx"), "old mod")
	write(t, filepath.Join(ClaudeWorkersDir(), ".claude-plugin", "marketplace.json"), "{}\n")
	r := SyncClaudeWorkers()
	if !r.Changed || r.Text != "updated" || r.Err != nil {
		t.Fatalf("%+v", r)
	}
	if got := read(t, filepath.Join(ClaudeWorkersPluginDir(), "hooks", "register.tsx")); got != wantRegister {
		t.Error("register.tsx was not refreshed")
	}
	if got := read(t, filepath.Join(ClaudeWorkersDir(), ".claude-plugin", "marketplace.json")); !strings.Contains(got, `"agent-net-workers"`) {
		t.Errorf("marketplace.json was not refreshed: %s", got)
	}
	if r := SyncClaudeWorkers(); r.Changed || r.Text != "ok (unchanged)" {
		t.Fatalf("second sync: %+v", r)
	}
}

// The daemon puts the link back only when setup recorded the owner's yes. A
// machine that never asked gets no link, and the folder alone is not enough.
func TestSyncClaudeWorkersRestoresTheLinkOnlyAfterAYes(t *testing.T) {
	h := fakeHome(t)
	if _, err := WriteClaudeWorkers(); err != nil {
		t.Fatal(err)
	}
	link := ClaudeWorkersSkillsLink()
	if r := SyncClaudeWorkers(); r.Changed || r.Text != "skipped (not installed)" {
		t.Fatalf("no answer: %+v", r)
	}
	if _, err := os.Lstat(link); err == nil {
		t.Fatal("sync made a link without the owner's yes")
	}
	write(t, ClaudeWorkersStatePath(), `{"asked":true,"installed":true,"dir":"`+ClaudeWorkersDir()+`"}`)
	if r := SyncClaudeWorkers(); !r.Changed || r.Err != nil {
		t.Fatalf("after a yes: %+v", r)
	}
	target, err := os.Readlink(link)
	if err != nil {
		t.Fatalf("no link at %s: %v", link, err)
	}
	if target != ClaudeWorkersPluginDir() {
		t.Errorf("link points at %q, want %q", target, ClaudeWorkersPluginDir())
	}
	if _, err := os.Stat(filepath.Join(h, ".claude", "settings.json")); err == nil {
		t.Error("the sync wrote a Claude settings file")
	}
}

// A foreign entry with the link's name is never replaced. The sync says so,
// with the one command that fixes it.
func TestSyncClaudeWorkersLeavesAForeignEntryAndReportsIt(t *testing.T) {
	fakeHome(t)
	if _, err := WriteClaudeWorkers(); err != nil {
		t.Fatal(err)
	}
	write(t, ClaudeWorkersStatePath(), `{"asked":true,"installed":true}`)
	foreign := ClaudeWorkersSkillsLink()
	write(t, filepath.Join(foreign, "theirs.txt"), "keep me")

	r := SyncClaudeWorkers()
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	if !strings.Contains(r.Note, "not agent-net's link") || r.Text != "off (a foreign entry has the name)" {
		t.Errorf("result: %+v", r)
	}
	if got := read(t, filepath.Join(foreign, "theirs.txt")); got != "keep me" {
		t.Error("the foreign entry was changed")
	}
}

// A user's own disable in Claude Code is reported, not undone.
func TestSyncClaudeWorkersReportsAUserDisable(t *testing.T) {
	fakeHome(t)
	if _, err := WriteClaudeWorkers(); err != nil {
		t.Fatal(err)
	}
	write(t, ClaudeWorkersStatePath(), `{"asked":true,"installed":true}`)
	if err := os.MkdirAll(filepath.Dir(ClaudeWorkersSkillsLink()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ClaudeWorkersPluginDir(), ClaudeWorkersSkillsLink()); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(home(), ".claude", "settings.json")
	write(t, settings, `{"enabledPlugins":{"`+ClaudeWorkersSkillsID+`":false}}`)

	r := SyncClaudeWorkers()
	if r.Text != "off (disabled in Claude Code)" || r.Note != "" {
		t.Errorf("result: %+v", r)
	}
	if got := read(t, settings); !strings.Contains(got, `"`+ClaudeWorkersSkillsID+`":false`) {
		t.Error("the user's disable was changed")
	}
	if _, err := os.Lstat(ClaudeWorkersSkillsLink()); err != nil {
		t.Error("the link was removed")
	}
}

// The link stays while the old marketplace copy runs: Claude Code itself
// enables only one copy. When the old entry is lost, the skills copy is
// already there, without a daemon start.
func TestSyncClaudeWorkersKeepsTheLinkWhileTheOldCopyRuns(t *testing.T) {
	fakeHome(t)
	if _, err := WriteClaudeWorkers(); err != nil {
		t.Fatal(err)
	}
	write(t, ClaudeWorkersStatePath(), `{"asked":true,"installed":true}`)
	link := ClaudeWorkersSkillsLink()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ClaudeWorkersPluginDir(), link); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(home(), ".claude", "settings.json")
	write(t, settings, `{"enabledPlugins":{"`+ClaudeWorkersOldID+`":true}}`)
	write(t, filepath.Join(home(), ".claude", "plugins", "installed_plugins.json"),
		`{"version":2,"plugins":{"`+ClaudeWorkersOldID+`":[{"scope":"user","version":"`+ClaudeWorkersPanelVersion()+`"}]}}`)

	r := SyncClaudeWorkers()
	if r.Text != "on (old marketplace copy)" || r.Err != nil {
		t.Errorf("old copy runs: %+v", r)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Error("the link was removed while the old copy runs: a lost old entry would leave no window")
	}
	write(t, settings, `{}`)
	r = SyncClaudeWorkers()
	if r.Err != nil {
		t.Fatalf("old entry lost: %+v", r)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Error("the link was not kept")
	}
	if s := ClaudeWorkersStatusNow(); s.OldRuns() || !s.Live() {
		t.Errorf("status after the move: %+v", s)
	}
}

// The skills folder on the owner's Mac is a git repository of his own. The
// link must never show up there as untracked or staged, so agent-net adds one
// line to info/exclude, once. Turning the window off removes the link and that
// line, and nothing else.
func TestClaudeWorkersLinkIsExcludedFromTheSkillsRepo(t *testing.T) {
	h := fakeHome(t)
	if _, err := WriteClaudeWorkers(); err != nil {
		t.Fatal(err)
	}
	write(t, ClaudeWorkersStatePath(), `{"asked":true,"installed":true}`)
	skills := filepath.Join(h, ".claude", "skills")
	mkdirs(t, skills)
	gitIn(t, skills, "init", "-q", ".")
	exclude := filepath.Join(skills, ".git", "info", "exclude")
	before := read(t, exclude)
	settings := filepath.Join(h, ".claude", "settings.json")
	write(t, settings, `{"keep":true}`)

	if r := SyncClaudeWorkers(); r.Err != nil {
		t.Fatalf("sync: %+v", r)
	}
	if !isSymlink(t, ClaudeWorkersSkillsLink()) {
		t.Fatal("the link was not written")
	}
	if got := read(t, exclude); strings.Count(got, "/agent-net-workers"+"\n") != 1 {
		t.Errorf("exclude after the first sync:\n%s", got)
	}
	if got := gitIn(t, skills, "status", "--porcelain"); strings.Contains(got, ClaudeWorkersPlugin) {
		t.Errorf("git status shows the link:\n%s", got)
	}

	if r := SyncClaudeWorkers(); r.Err != nil {
		t.Fatalf("second sync: %+v", r)
	}
	if got := read(t, exclude); strings.Count(got, "/agent-net-workers"+"\n") != 1 {
		t.Errorf("the second sync added the line again:\n%s", got)
	}
	if got := read(t, settings); got != `{"keep":true}` {
		t.Errorf("the settings file was written: %s", got)
	}
	if _, err := os.Stat(filepath.Join(skills, ".gitignore")); err == nil {
		t.Error("a .gitignore was written")
	}

	removed, foreign, err := RemoveClaudeWorkersLink()
	if err != nil {
		t.Fatal(err)
	}
	if !removed || foreign != "" {
		t.Fatalf("remove: removed=%v foreign=%q", removed, foreign)
	}
	if _, err := os.Lstat(ClaudeWorkersSkillsLink()); !os.IsNotExist(err) {
		t.Error("the link stayed")
	}
	if got := read(t, exclude); got != before {
		t.Errorf("the exclude was not restored:\nbefore %q\nafter  %q", before, got)
	}
}

// The sync writes agent-net's own files, the link and that one exclude line.
// Nothing else changes, and a settings file that exists keeps its bytes.
func TestClaudeWorkersSyncWritesOnlyTheLinkAndTheExclude(t *testing.T) {
	h := fakeHome(t)
	if _, err := WriteClaudeWorkers(); err != nil {
		t.Fatal(err)
	}
	write(t, ClaudeWorkersStatePath(), `{"asked":true,"installed":true}`)
	skills := filepath.Join(h, ".claude", "skills")
	mkdirs(t, skills)
	gitIn(t, skills, "init", "-q", ".")
	settings := filepath.Join(h, ".claude", "settings.json")
	write(t, settings, `{"keep":true}`)
	exclude := filepath.Join(skills, ".git", "info", "exclude")
	link := filepath.Join(skills, "agent-net-workers")

	before := treeState(t, h)
	if r := SyncClaudeWorkers(); r.Err != nil {
		t.Fatalf("sync: %+v", r)
	}
	after := treeState(t, h)

	allowed := func(path string) bool {
		switch path {
		case link, exclude:
			return true
		}
		for _, dir := range []string{
			filepath.Join(h, ".local", "share", "agent-net"),
			filepath.Join(h, "config"),
		} {
			if strings.HasPrefix(path, dir+string(filepath.Separator)) {
				return true
			}
		}
		return false
	}
	for path, state := range after {
		if before[path] == state {
			continue
		}
		if !allowed(path) {
			t.Errorf("the sync wrote %s outside agent-net's folder", path)
		}
	}
	for path := range before {
		if _, ok := after[path]; !ok {
			t.Errorf("the sync removed %s", path)
		}
	}
	if got := read(t, settings); got != `{"keep":true}` {
		t.Errorf("the settings file was written: %s", got)
	}
	if got := read(t, exclude); !strings.Contains(got, "/agent-net-workers\n") {
		t.Errorf("the exclude has no line:\n%s", got)
	}
}

// A folder that is not in a git work tree needs no exclude, and the sync must
// not create a repository there.
func TestClaudeWorkersLinkLeavesANonGitSkillsFolderAlone(t *testing.T) {
	h := fakeHome(t)
	if _, err := WriteClaudeWorkers(); err != nil {
		t.Fatal(err)
	}
	write(t, ClaudeWorkersStatePath(), `{"asked":true,"installed":true}`)
	skills := filepath.Join(h, ".claude", "skills")
	mkdirs(t, skills)

	if r := SyncClaudeWorkers(); r.Err != nil {
		t.Fatalf("sync: %+v", r)
	}
	if !isSymlink(t, ClaudeWorkersSkillsLink()) {
		t.Fatal("the link was not written")
	}
	if err := exec.Command("git", "-C", skills, "rev-parse", "--git-dir").Run(); err == nil {
		t.Fatal("the sync made the skills folder a git repository")
	}
	if _, err := os.Stat(filepath.Join(skills, ".gitignore")); err == nil {
		t.Error("a .gitignore was written")
	}
}

// The status reads enabledPlugins without touching the settings file.
func TestClaudeWorkersStatusReadsTheLiveState(t *testing.T) {
	fakeHome(t)
	if _, err := WriteClaudeWorkers(); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(home(), ".claude", "settings.json")
	write(t, settings, `{"enabledPlugins":{"`+ClaudeWorkersOldID+`":true}}`)
	write(t, filepath.Join(home(), ".claude", "plugins", "installed_plugins.json"),
		`{"version":2,"plugins":{"`+ClaudeWorkersOldID+`":[{"scope":"user","version":"`+ClaudeWorkersPanelVersion()+`"}]}}`)
	s := ClaudeWorkersStatusNow()
	if s.LinkOK || !s.OldEnabled || !s.OldInstalled || !s.OldRuns() || !s.Live() {
		t.Errorf("old copy: %+v", s)
	}
	if err := os.MkdirAll(filepath.Dir(ClaudeWorkersSkillsLink()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ClaudeWorkersPluginDir(), ClaudeWorkersSkillsLink()); err != nil {
		t.Fatal(err)
	}
	s = ClaudeWorkersStatusNow()
	if !s.LinkOK || !s.OldEnabled || !s.OldRuns() || s.Disabled || !s.Live() {
		t.Errorf("old copy plus link: %+v", s)
	}
	write(t, settings, `{"enabledPlugins":{"`+ClaudeWorkersSkillsID+`":false}}`)
	s = ClaudeWorkersStatusNow()
	if !s.LinkOK || !s.Disabled || s.Live() {
		t.Errorf("disabled: %+v", s)
	}
	if _, err := os.Stat(settings); err != nil {
		t.Fatal(err)
	}
}

// A settings file that is a link is never written: the old marketplace
// entries stay and the skills link is ready for the day they are lost.
func TestMigrateClaudeWorkersLeavesASettingsLinkAlone(t *testing.T) {
	h := fakeHome(t)
	bin := filepath.Join(h, "bin")
	write(t, filepath.Join(bin, "claude"), "#!/bin/sh\nexit 1\n")
	if err := os.Chmod(filepath.Join(bin, "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := WriteClaudeWorkers(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := EnsureClaudeWorkersLink(); err != nil {
		t.Fatal(err)
	}
	dotfiles := filepath.Join(h, "dotfiles", "settings.json")
	write(t, dotfiles, `{"enabledPlugins":{"`+ClaudeWorkersOldID+`":true},"extraKnownMarketplaces":{"agent-net":{}}}`)
	settings := filepath.Join(h, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settings), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dotfiles, settings); err != nil {
		t.Fatal(err)
	}
	note := MigrateClaudeWorkers(context.Background())
	if note != "" {
		t.Errorf("note: %q", note)
	}
	if got := read(t, dotfiles); !strings.Contains(got, ClaudeWorkersOldID) {
		t.Error("the linked settings file was changed")
	}
	if s := ClaudeWorkersStatusNow(); !s.SettingsLinked || !s.OldEnabled || s.SettingsWritable {
		t.Errorf("status: %+v", s)
	}
}

// When the enabled entry alone is lost, an installed old copy blocks the
// skills copy. The daemon removes that installed copy; the command writes no
// settings key, so a linked settings file is left byte for byte. This is the
// owner's loss: the settings file lost its marketplace entry too, but Claude
// Code's own marketplace list still has it.
func TestMigrateClaudeWorkersUninstallsTheBlockingOldCopyOnALinkedSettingsFile(t *testing.T) {
	h := fakeHome(t)
	if _, err := WriteClaudeWorkers(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := EnsureClaudeWorkersLink(); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(h, "calls")
	bin := filepath.Join(h, "bin")
	write(t, filepath.Join(bin, "claude"), `#!/bin/sh
echo "$*" >> "`+calls+`"
case "$1 $2" in
  "plugin uninstall") printf '%s\n' '{"version":2,"plugins":{}}' > "`+filepath.Join(h, ".claude", "plugins", "installed_plugins.json")+`" ;;
esac
`)
	if err := os.Chmod(filepath.Join(bin, "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	dotfiles := filepath.Join(h, "dotfiles", "settings.json")
	write(t, dotfiles, `{}`)
	settings := filepath.Join(h, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settings), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dotfiles, settings); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(h, ".claude", "plugins", "known_marketplaces.json"),
		`{"agent-net":{"source":{"source":"directory","path":"/tmp/market"}}}`)
	write(t, filepath.Join(h, ".claude", "plugins", "installed_plugins.json"),
		`{"version":2,"plugins":{"`+ClaudeWorkersOldID+`":[{"scope":"user","version":"`+ClaudeWorkersPanelVersion()+`"}]}}`)
	before := read(t, dotfiles)
	if s := ClaudeWorkersStatusNow(); !s.BlockedByInstalledCopy() || s.Marketplace || !s.KnownMarketplace {
		t.Fatalf("the loss was not read as blocked: %+v", s)
	}
	if note := MigrateClaudeWorkers(context.Background()); note != "" {
		t.Errorf("note: %q", note)
	}
	got := read(t, calls)
	if !strings.Contains(got, "plugin uninstall "+ClaudeWorkersOldID+" -s user") {
		t.Errorf("the blocking old copy was not uninstalled:\n%s", got)
	}
	if s := ClaudeWorkersStatusNow(); s.OldInstalled || !s.Live() {
		t.Errorf("status: %+v", s)
	}
	if after := read(t, dotfiles); after != before {
		t.Errorf("the linked settings file was written:\nbefore %s\nafter  %s", before, after)
	}
}

// A user's explicit false for the old id is respected: the repair does not
// remove the installed copy and bring the window back.
func TestMigrateClaudeWorkersKeepsAnExplicitOldDisable(t *testing.T) {
	h := fakeHome(t)
	if _, err := WriteClaudeWorkers(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := EnsureClaudeWorkersLink(); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(h, "calls")
	bin := filepath.Join(h, "bin")
	write(t, filepath.Join(bin, "claude"), "#!/bin/sh\necho \"$*\" >> \""+calls+"\"\n")
	if err := os.Chmod(filepath.Join(bin, "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	settings := filepath.Join(h, ".claude", "settings.json")
	write(t, settings, `{"enabledPlugins":{"`+ClaudeWorkersOldID+`":false},"extraKnownMarketplaces":{"agent-net":{}}}`)
	write(t, filepath.Join(h, ".claude", "plugins", "installed_plugins.json"),
		`{"version":2,"plugins":{"`+ClaudeWorkersOldID+`":[{"scope":"user","version":"`+ClaudeWorkersPanelVersion()+`"}]}}`)
	if note := MigrateClaudeWorkers(context.Background()); note != "" {
		t.Errorf("note: %q", note)
	}
	if _, err := os.Stat(calls); err == nil {
		t.Errorf("a claude command ran for a user disable:\n%s", read(t, calls))
	}
	if s := ClaudeWorkersStatusNow(); !s.Disabled || s.Live() {
		t.Errorf("status: %+v", s)
	}
}

// When the settings file is agent-net's to write, the old marketplace plugin
// goes after Claude Code lists the skills copy.
func TestMigrateClaudeWorkersRemovesTheOldCopy(t *testing.T) {
	h := fakeHome(t)
	if _, err := WriteClaudeWorkers(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := EnsureClaudeWorkersLink(); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(h, ".claude", "settings.json")
	write(t, settings, `{"enabledPlugins":{"`+ClaudeWorkersOldID+`":true},"extraKnownMarketplaces":{"agent-net":{}}}`)
	calls := filepath.Join(h, "calls")
	bin := filepath.Join(h, "bin")
	write(t, filepath.Join(bin, "claude"), `#!/bin/sh
echo "$*" >> "`+calls+`"
case "$1 $2" in
  "plugin list") printf '%s\n' '[{"id":"`+ClaudeWorkersSkillsID+`","enabled":false}]' ;;
  "plugin marketplace") python3 - "$3" "`+settings+`" <<'PY'
import json,sys
d=json.load(open(sys.argv[2]))
d.pop("enabledPlugins",None); d.pop("extraKnownMarketplaces",None)
json.dump(d,open(sys.argv[2],"w"))
PY
  ;;
esac
`)
	if err := os.Chmod(filepath.Join(bin, "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if note := MigrateClaudeWorkers(context.Background()); note != "" {
		t.Errorf("note: %q", note)
	}
	got := read(t, calls)
	for _, want := range []string{
		"plugin list --json",
		"plugin uninstall " + ClaudeWorkersOldID + " -s user",
		"plugin marketplace remove agent-net",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in the claude calls:\n%s", want, got)
		}
	}
	if s := ClaudeWorkersStatusNow(); s.OldEnabled || s.OldRegistered {
		t.Errorf("the old entries stayed: %+v", s)
	}
}
