package quotaaxi

import (
	"encoding/json"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeNode writes a node that prints version for --version.
func fakeNode(t *testing.T, dir, version string) string {
	t.Helper()
	path := filepath.Join(dir, "node")
	body := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo v" + version + "; exit 0; fi\nexit 1\n"
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func fakeLoginPath(t *testing.T, path string) {
	t.Helper()
	shell := filepath.Join(t.TempDir(), "shell")
	body := "#!/bin/sh\nprintf '%s\\0' '" + path + "' '' '' '' '' '' '' '' ''\n"
	if err := os.WriteFile(shell, []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", shell)
}

// setupPath gives a temp home, a compatible Node and an empty PATH. Discovery
// stays inside the test tree.
func setupPath(t *testing.T, version string) (home, bin string) {
	t.Helper()
	home = t.TempDir()
	restoreRoot := SetDiscoveryRootForTesting(os.TempDir())
	t.Cleanup(restoreRoot)
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("AGENT_NET_DATA_DIR", "")
	bin = t.TempDir()
	fakeNode(t, bin, version)
	t.Setenv("PATH", bin)
	fakeLoginPath(t, bin)
	oldDirs := systemNodeDirs
	systemNodeDirs = nil
	t.Cleanup(func() { systemNodeDirs = oldDirs })
	return home, bin
}

func fakeQuotaVersion(t *testing.T, path, version, calls string) {
	t.Helper()
	body := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then printf '%s\\n' \"$QUOTA_VERSION\" >> \"$QUOTA_VERSION_CALLS\"; echo \"quota-axi $QUOTA_VERSION\"; exit 0; fi\nexit 0\n"
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUOTA_VERSION", version)
	t.Setenv("QUOTA_VERSION_CALLS", calls)
}

func TestInstalledVersionCacheUsesMtime(t *testing.T) {
	path := filepath.Join(t.TempDir(), quotaCommand)
	calls := filepath.Join(t.TempDir(), "version-calls")
	fakeQuotaVersion(t, path, "0.1.68", calls)
	if got, err := InstalledVersion(path); err != nil || got != "0.1.68" {
		t.Fatalf("first version: %q %v", got, err)
	}
	if got, err := InstalledVersion(path); err != nil || got != "0.1.68" {
		t.Fatalf("cached version: %q %v", got, err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then printf '%s\\n' \"$QUOTA_VERSION\" >> \"$QUOTA_VERSION_CALLS\"; echo \"quota-axi $QUOTA_VERSION\"; exit 0; fi\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUOTA_VERSION", "0.1.69")
	changed := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, changed, changed); err != nil {
		t.Fatal(err)
	}
	if got, err := InstalledVersion(path); err != nil || got != "0.1.69" {
		t.Fatalf("version after mtime change: %q %v", got, err)
	}
	if got, err := os.ReadFile(calls); err != nil || strings.TrimSpace(string(got)) != "0.1.68\n0.1.69" {
		t.Fatalf("version command cache invalidation: %q %v", got, err)
	}
}

func TestDiscoverFindsAllCopies(t *testing.T) {
	home, _ := setupPath(t, "22.19.0")
	first := filepath.Join(t.TempDir(), "first")
	second := filepath.Join(t.TempDir(), "second")
	for _, dir := range []string{first, second, filepath.Join(home, ".local", "bin")} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "quota-axi"), []byte("#!/bin/sh\necho 0.1.66\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", first+string(os.PathListSeparator)+second+string(os.PathListSeparator)+os.Getenv("PATH"))
	fakeLoginPath(t, os.Getenv("PATH"))
	copies := Discover("")
	if len(copies) != 3 {
		t.Fatalf("got copies: %+v", copies)
	}
	for _, copy := range copies {
		if !copy.Runs || copy.Version != "0.1.66" {
			t.Errorf("bad copy: %+v", copy)
		}
	}
}

func TestDiscoverReportsMissingNode(t *testing.T) {
	home := t.TempDir()
	restoreRoot := SetDiscoveryRootForTesting(os.TempDir())
	t.Cleanup(restoreRoot)
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("PATH", t.TempDir())
	fakeLoginPath(t, t.TempDir())
	oldDirs := systemNodeDirs
	systemNodeDirs = nil
	t.Cleanup(func() { systemNodeDirs = oldDirs })
	dir := t.TempDir()
	path := filepath.Join(dir, quotaCommand)
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho 0.1.69\n"), 0755); err != nil {
		t.Fatal(err)
	}
	copies := Discover(path)
	if len(copies) != 1 || copies[0].Runs || copies[0].Version != "" {
		t.Fatalf("copy without Node: %+v", copies)
	}
}

func TestDecidePrefersOwnerCopyThenPrivate(t *testing.T) {
	cases := []struct {
		name   string
		copies []Copy
		want   string
	}{
		{"owner first", []Copy{{Path: "/a", Runs: true}, {Path: "/p", Runs: true, Private: true}}, "/a"},
		{"first owner wins", []Copy{{Path: "/a", Runs: true}, {Path: "/b", Runs: true}}, "/a"},
		{"broken owner skipped", []Copy{{Path: "/a", Runs: false}, {Path: "/p", Runs: true, Private: true}}, "/p"},
		{"none", []Copy{{Path: "/a", Runs: false}}, ""},
	}
	for _, c := range cases {
		if got := Decide(c.copies).Path; got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestFindUsesAnOlderOwnerCopyWithoutAVersionGate(t *testing.T) {
	setupPath(t, "22.19.0")
	user := filepath.Join(t.TempDir(), quotaCommand)
	private := Binary()
	if err := os.MkdirAll(filepath.Dir(private), 0o755); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(t.TempDir(), "version-calls")
	fakeQuotaVersion(t, user, "0.1.65", calls)
	if err := os.WriteFile(private, []byte("#!/bin/sh\necho 0.1.69\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, ok := Path(user); !ok || got != user {
		t.Fatalf("copy selected: %q %v", got, ok)
	}
}

func TestRemoveDeletesThePrivateFolder(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	if err := os.MkdirAll(filepath.Dir(Binary()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(Binary(), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	removed, err := Remove()
	if err != nil || !removed {
		t.Fatalf("remove: %v %v", removed, err)
	}
	if _, err := os.Stat(Prefix()); !os.IsNotExist(err) {
		t.Fatalf("private folder remained: %v", err)
	}
	if removed, err := Remove(); err != nil || removed {
		t.Fatalf("second remove: %v %v", removed, err)
	}
}

func TestRemoveChoiceDeletesAnOlderRecord(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "quota-axi-choice.json")
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveChoice(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("record remains: %v", err)
	}
	if err := RemoveChoice(dir); err != nil {
		t.Fatalf("second remove: %v", err)
	}
}

// fakeQuotaEnv writes a quota-axi that prints the PATH, HOME and USER it
// received as JSON.
func fakeQuotaEnv(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "quota-axi")
	body := "#!/bin/sh\nprintf '{\"path\":\"%s\",\"home\":\"%s\",\"user\":\"%s\"}\\n' \"$PATH\" \"$HOME\" \"$USER\"\n"
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

type quotaEnv struct {
	Path string `json:"path"`
	Home string `json:"home"`
	User string `json:"user"`
}

func runFakeQuotaEnv(t *testing.T, path string) quotaEnv {
	t.Helper()
	cmd := exec.Command(path)
	env, err := NodeExecEnv(path)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var e quotaEnv
	if err := json.Unmarshal(out, &e); err != nil {
		t.Fatalf("fake quota-axi output %q: %v", out, err)
	}
	return e
}

func TestNodeExecEnvUsesHarnessSearchPathAndFillsUserIdentity(t *testing.T) {
	home := t.TempDir()
	oldHome := homeDir
	homeDir = func() (string, error) { return home, nil }
	t.Cleanup(func() { homeDir = oldHome })
	saved := systemNodeDirs
	systemNodeDirs = nil
	t.Cleanup(func() { systemNodeDirs = saved })

	t.Setenv("HOME", "")
	t.Setenv("USER", "")
	t.Setenv("PATH", t.TempDir())
	fakeLoginPath(t, "/usr/bin:/bin")

	dir := t.TempDir()
	fakeNode(t, dir, "22.19.0")
	got := runFakeQuotaEnv(t, fakeQuotaEnv(t, dir))

	if want := filepath.Join(home, ".local", "bin"); !strings.Contains(got.Path, want) {
		t.Errorf("quota-axi PATH %q does not contain %q", got.Path, want)
	}
	if !strings.Contains(got.Path, "/opt/homebrew/bin") {
		t.Errorf("quota-axi PATH %q does not contain /opt/homebrew/bin", got.Path)
	}
	if !strings.HasPrefix(got.Path, dir+string(os.PathListSeparator)) {
		t.Errorf("the quota-axi folder is not first on PATH: %q", got.Path)
	}
	if got.Home != home {
		t.Errorf("HOME: %q, want %q", got.Home, home)
	}
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if got.User != current.Username {
		t.Errorf("USER: %q, want %q", got.User, current.Username)
	}
}

func TestNodeExecEnvKeepsAnExistingHome(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "owner-home")
	t.Setenv("HOME", existing)
	t.Setenv("USER", "")
	t.Setenv("PATH", t.TempDir())
	fakeLoginPath(t, "/usr/bin:/bin")
	fakeNode(t, dir, "22.19.0")
	got := runFakeQuotaEnv(t, fakeQuotaEnv(t, dir))
	if got.Home != existing {
		t.Errorf("HOME: %q, want the existing %q", got.Home, existing)
	}
}

func TestNodeExecEnvStopsUpdateNoticeFromSecondJSONDocument(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	fakeLoginPath(t, "/usr/bin:/bin")
	fakeNode(t, dir, "22.19.0")
	path := filepath.Join(dir, quotaCommand)
	body := "#!/bin/sh\nprintf '%s\\n' \"$NO_UPDATE_NOTIFIER\"\n"
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	env, err := NodeExecEnv(path)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(path)
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) != "1" {
		t.Fatalf("NO_UPDATE_NOTIFIER %q %v", out, err)
	}
}

func TestNodeExecEnvKeepsOwnersUpdateNotifierSetting(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	t.Setenv("NO_UPDATE_NOTIFIER", "0")
	fakeLoginPath(t, "/usr/bin:/bin")
	fakeNode(t, dir, "22.19.0")
	env, err := NodeExecEnv(filepath.Join(dir, quotaCommand))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, kv := range env {
		if kv == "NO_UPDATE_NOTIFIER=0" {
			found = true
		}
	}
	if !found {
		t.Fatalf("owner setting lost: %v", env)
	}
}

func TestServiceEnvironmentKeepsOnlyPathSettings(t *testing.T) {
	temp := t.TempDir()
	env := ServiceEnvironment("/home/owner", []string{
		"PATH=/usr/bin",
		"XDG_DATA_HOME=" + temp,
		"OPENCODE_DB=" + temp + "/db",
		"HOME=/elsewhere",
		"OPENAI_API_KEY=secret",
	})
	want := []string{"HOME=/home/owner", "OPENCODE_DB=" + temp + "/db", "XDG_DATA_HOME=" + temp}
	if strings.Join(env, "\n") != strings.Join(want, "\n") {
		t.Fatalf("env:\n%q\nwant:\n%q", env, want)
	}
}

// go test puts t.TempDir() under GOTMPDIR, which differs from os.TempDir()
// when workers set it. A fake quota-axi there must still be found, and one
// outside both temp roots must stay hidden.
func TestDiscoveryRootAcceptsGoTmpDir(t *testing.T) {
	tempRoot, goTmp, outside := t.TempDir(), t.TempDir(), t.TempDir()
	t.Cleanup(SetDiscoveryRootForTesting(filepath.Join(tempRoot, "only-here")))
	t.Setenv("GOTMPDIR", goTmp)
	nodeDir := t.TempDir()
	fakeNode(t, nodeDir, "22.19.0")
	t.Setenv("PATH", nodeDir)
	script := "#!/bin/sh\necho 0.1.69\n"
	write := func(dir string) string {
		p := filepath.Join(dir, "quota-axi")
		if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	inGoTmp, out := write(goTmp), write(outside)
	if got := Discover(inGoTmp); len(got) != 1 || got[0].Path != inGoTmp || !got[0].Runs {
		t.Fatalf("copy under GOTMPDIR was not found: %+v", got)
	}
	if got := Discover(out); len(got) != 0 {
		t.Fatalf("copy outside the temp roots was found: %+v", got)
	}
}
