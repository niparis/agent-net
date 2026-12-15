package daemon

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/harnesses"
	"github.com/niparis/agent-net/internal/protocol"
)

// fakeNixStoreDir is the store folder of fakeNixTree, below the fake Nix root.
const fakeNixStoreDir = "store/aaaaaaaa-zsh-5.9/bin"

// fakeNixTree makes the Nix store and the profile folders that name it, as a
// machine with nix-darwin and Home Manager has: a real folder whose zsh and
// bash are links into the store (as ~/.nix-profile/bin is), and a folder that
// is itself a link into the store (as /etc/profiles/per-user/<user> is).
func fakeNixTree(t *testing.T) (nixRoot, linkProfile, linkedProfile string) {
	t.Helper()
	root := t.TempDir()
	nixRoot = filepath.Join(root, "nix")
	store := filepath.Join(nixRoot, fakeNixStoreDir)
	if err := os.MkdirAll(store, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"zsh", "bash", "fish", "git", "python3"} {
		writeExecutable(t, filepath.Join(store, name), "#!/bin/sh\n")
	}
	linkProfile = filepath.Join(root, "profile", "bin")
	if err := os.MkdirAll(linkProfile, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"zsh", "bash", "fish"} {
		if err := os.Symlink(filepath.Join(store, name), filepath.Join(linkProfile, name)); err != nil {
			t.Fatal(err)
		}
	}
	user := filepath.Join(root, "profiles", "user")
	if err := os.MkdirAll(filepath.Dir(user), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(store), user); err != nil {
		t.Fatal(err)
	}
	return nixRoot, linkProfile, filepath.Join(user, "bin")
}

// fakeAgySandboxRoots points the agy environment fix at a test's Nix root and
// shell list, and puts the real ones back afterwards.
func fakeAgySandboxRoots(t *testing.T, nixRoot, shellsFile string) {
	t.Helper()
	agyRootsMu.Lock()
	oldNix, oldShells := agyNixRoot, agyShellsFile
	agyNixRoot, agyShellsFile = nixRoot, shellsFile
	agyRootsMu.Unlock()
	t.Cleanup(func() {
		agyRootsMu.Lock()
		agyNixRoot, agyShellsFile = oldNix, oldShells
		agyRootsMu.Unlock()
	})
}

// fakeSystemShell is an executable named after one of agy's shells, outside any
// store, for the fake shell list of a test.
func fakeSystemShell(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	writeExecutable(t, p, "#!/bin/sh\n")
	return p
}

// fakeShellsFile is an OS shell list of a test.
func fakeShellsFile(t *testing.T, shells ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "shells")
	body := "# shells of a test\n" + strings.Join(shells, "\n") + "\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// The login PATH of a Nix machine puts the store's folders first, and every
// sandboxed agy command failed there. They move after /usr/bin and /bin, keep
// their own order, and no folder is dropped.
func TestAgySandboxPATHMovesNixDirsAfterTheSystemOnes(t *testing.T) {
	nixRoot, linkProfile, linkedProfile := fakeNixTree(t)
	shims := filepath.Join(t.TempDir(), "agent-shims")
	if err := os.MkdirAll(shims, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(nixRoot, fakeNixStoreDir, "zsh"), filepath.Join(shims, "zsh")); err != nil {
		t.Fatal(err)
	}
	path := strings.Join([]string{linkProfile, "/opt/homebrew/bin", "/usr/bin", "/bin", linkedProfile, shims}, string(os.PathListSeparator))
	want := strings.Join([]string{"/opt/homebrew/bin", "/usr/bin", "/bin", linkProfile, linkedProfile, shims}, string(os.PathListSeparator))
	if got := agySandboxPATH(path, nixRoot); got != want {
		t.Fatalf("PATH = %q, want %q", got, want)
	}
}

// A machine without the system's folders, as NixOS has, gets the store's
// folders at the tail.
func TestAgySandboxPATHWithoutSystemDirsPutsThemLast(t *testing.T) {
	nixRoot, linkProfile, _ := fakeNixTree(t)
	path := strings.Join([]string{linkProfile, "/run/current-system/sw/bin", "/home/nix/.local/bin"}, string(os.PathListSeparator))
	want := strings.Join([]string{"/run/current-system/sw/bin", "/home/nix/.local/bin", linkProfile}, string(os.PathListSeparator))
	if got := agySandboxPATH(path, nixRoot); got != want {
		t.Fatalf("PATH = %q, want %q", got, want)
	}
}

// A machine without Nix keeps the PATH it had, character for character.
func TestAgySandboxPATHLeavesANixlessPATHAsItIs(t *testing.T) {
	path := "/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	if got := agySandboxPATH(path, filepath.Join(t.TempDir(), "nix")); got != path {
		t.Fatalf("PATH = %q, want %q", got, path)
	}
}

// agy runs the command's shell from $SHELL, which on a Nix machine is a link
// into the store. The system shell of the same name replaces it, and the OS's
// own list wins over the fixed fallbacks. Both system shells live in a temp
// folder, so the case does not depend on the shells of the machine.
func TestAgySandboxShellUsesTheSystemShellOfTheSameName(t *testing.T) {
	nixRoot, linkProfile, _ := fakeNixTree(t)
	systemZsh := fakeSystemShell(t, "zsh")
	systemBash := fakeSystemShell(t, "bash")
	shells := fakeShellsFile(t, systemZsh, systemBash)
	cases := []struct {
		name, shell, want string
	}{
		{"a listed shell", filepath.Join(linkProfile, "zsh"), systemZsh},
		{"a listed shell of its own", filepath.Join(linkProfile, "bash"), systemBash},
		{"a shell the OS does not list", filepath.Join(linkProfile, "fish"), "/bin/sh"},
	}
	for _, c := range cases {
		if got := agySandboxShell(c.shell, nixRoot, shells); got != c.want {
			t.Errorf("%s: shell %q became %q, want %q", c.name, c.shell, got, c.want)
		}
	}
}

// A shell outside the store is kept, and so is one that is not there: agy's
// sandbox is the one that says what it can run.
func TestAgySandboxShellKeepsAShellOutsideTheStore(t *testing.T) {
	nixRoot, _, _ := fakeNixTree(t)
	systemZsh := fakeSystemShell(t, "zsh")
	shells := fakeShellsFile(t, systemZsh)
	for _, shell := range []string{systemZsh, filepath.Join(t.TempDir(), "zsh"), ""} {
		if got := agySandboxShell(shell, nixRoot, shells); got != shell {
			t.Errorf("shell %q became %q, want it kept", shell, got)
		}
	}
}

// The environment of an owner agy session is what its sandbox runs commands
// with: a start must give it the system shell and a PATH whose Nix folders come
// after the system's.
func TestSessionStartAgySandboxEnv(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	nixRoot, linkProfile, _ := fakeNixTree(t)
	systemZsh := fakeSystemShell(t, "zsh")
	fakeAgySandboxRoots(t, nixRoot, fakeShellsFile(t, systemZsh))
	t.Setenv("SHELL", filepath.Join(linkProfile, "zsh"))
	t.Setenv("PATH", "/usr/bin:/bin")
	_, log := fakeOpenHerdr(t)
	g := startGateway(t, t.TempDir(), "")
	bins := fakeBin(t, "agy")
	login := strings.Join([]string{linkProfile, "/opt/fake/bin"}, string(os.PathListSeparator))
	n := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.HarnessPaths = bins
		c.HarnessSearch = &harnesses.Options{LoginShellPATH: func(context.Context) string { return login }}
		c.AgySummaries = fakeAgySummaries(t)
	})
	repo := newRepo(t, "shop")
	n.register(t, repo)
	var r sessionStartTestResult
	mustJSON(t, n.cli.mustCall("session_start", map[string]any{"project": "shop", "harness": "agy"}), &r)
	requireHerdrOpened(t, log, "shop", bins["agy"])
	requirePaneSandboxEnv(t, log, linkProfile, systemZsh)
}

// A resume gives the same environment as the start it continues.
func TestSessionResumeAgySandboxEnv(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	nixRoot, linkProfile, _ := fakeNixTree(t)
	systemZsh := fakeSystemShell(t, "zsh")
	fakeAgySandboxRoots(t, nixRoot, fakeShellsFile(t, systemZsh))
	t.Setenv("SHELL", filepath.Join(linkProfile, "zsh"))
	t.Setenv("PATH", "/usr/bin:/bin")
	login := strings.Join([]string{linkProfile, "/opt/fake/bin"}, string(os.PathListSeparator))
	rg := newResumedAgyRig(t, scaled(8*time.Second), testLoginPATH(login))
	var r sessionStartTestResult
	mustJSON(t, rg.n.cli.mustCall("session_resume", map[string]string{"session_id": rg.id}), &r)
	requireHerdrOpened(t, rg.log, "shop", rg.n.d.cfg.HarnessPaths["agy"], "--conversation", rg.native)
	requirePaneSandboxEnv(t, rg.log, linkProfile, systemZsh)
}

// An agy worker's process gets the same environment. A resume runs startAgy
// again, so this covers both.
func TestAgyWorkerSandboxEnv(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	nixRoot, linkProfile, _ := fakeNixTree(t)
	systemZsh := fakeSystemShell(t, "zsh")
	fakeAgySandboxRoots(t, nixRoot, fakeShellsFile(t, systemZsh))
	t.Setenv("SHELL", filepath.Join(linkProfile, "zsh"))
	t.Setenv("PATH", "/usr/bin:/bin")
	login := strings.Join([]string{linkProfile, "/opt/fake/bin"}, string(os.PathListSeparator))
	w, dir, _ := startAgyNode(t, shortSet, testLoginPATH(login))
	w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "agy", Model: "gemini-3.8-flash-low", Task: "FAKE:exit", Isolation: protocol.IsolationWorktree})
	rec := agyRecords(dir)[0]
	if rec.Shell != systemZsh {
		t.Fatalf("worker SHELL = %q, want %q", rec.Shell, systemZsh)
	}
	requireAgySandboxPath(t, rec.Path, linkProfile, "/opt/fake/bin")
}

// requireAgySandboxPath checks the PATH agy gets: the folder that resolves into
// the store sits at its tail, and every other folder is still there ahead of it.
func requireAgySandboxPath(t *testing.T, path, nixDir string, others ...string) {
	t.Helper()
	dirs := filepath.SplitList(path)
	if len(dirs) == 0 || dirs[len(dirs)-1] != nixDir {
		t.Fatalf("PATH = %q, want %q at its tail", path, nixDir)
	}
	for _, dir := range append([]string{"/usr/bin", "/bin"}, others...) {
		if i := slices.Index(dirs, dir); i < 0 || i >= len(dirs)-1 {
			t.Fatalf("PATH = %q: %s must come before %s", path, dir, nixDir)
		}
	}
}

// requirePaneSandboxEnv checks the PATH and SHELL of the pane environment file
// the typed agy line reads.
func requirePaneSandboxEnv(t *testing.T, log, nixDir, shell string) {
	t.Helper()
	if got := paneEnvValue(t, log, "SHELL"); got != shell {
		t.Fatalf("pane SHELL = %q, want %q", got, shell)
	}
	requireAgySandboxPath(t, paneEnvValue(t, log, "PATH"), nixDir, "/opt/fake/bin")
}

// paneEnvValue is one variable of the pane environment file.
func paneEnvValue(t *testing.T, log, name string) string {
	t.Helper()
	env := string(mustRead(t, paneEnvFile(t, log)))
	for _, line := range strings.Split(env, "\n") {
		if value, ok := strings.CutPrefix(line, "export "+name+"="); ok {
			return value
		}
	}
	t.Fatalf("the pane environment has no %s: %q", name, env)
	return ""
}
