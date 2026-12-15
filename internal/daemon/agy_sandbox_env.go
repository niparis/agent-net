package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Antigravity can run every shell command in its own sandbox. On macOS that
// sandbox cannot exec a program in the Nix store: it stops with
// "execvp() of '/etc/profiles/per-user/<user>/bin/zsh' failed: Operation not
// permitted", exit 71. The login PATH of a machine with nix-darwin and Home
// Manager names the Nix program folders first, and their zsh, sh, bash, git and
// python3 are links into the store. agy runs the shell from $SHELL and bare
// zsh, git and python3 from $PATH, so on such a machine every sandboxed command
// failed at once (friction of 2026-12-15).
//
// The fix keeps every folder and shell agy had, and only changes the order and
// the shell: a program folder that resolves into the store moves to the end of
// PATH, and a shell in the store becomes the system shell of the same name.
// Nothing here checks the OS. A machine without Nix has no folder or shell that
// resolves into the store, and its PATH and SHELL come back as they were.

// The Nix store's folder and the OS's shell list are variables, not constants,
// so a test can point them at a temporary tree of its own. The lock keeps a
// test's swap out of a worker start that another test runs at the same time.
var (
	agyRootsMu    sync.RWMutex
	agyNixRoot    = "/nix"
	agyShellsFile = "/etc/shells"
)

// agyShellNames are the shells agy can run a command with, so a folder that
// holds one of them is a folder agy's sandbox would exec.
var agyShellNames = []string{"zsh", "sh", "bash"}

// agySystemShells is where to look for a shell outside the store, after the
// OS's own list. /bin/sh is always there, so one is always found.
var agySystemShells = []string{"/bin/zsh", "/bin/bash", "/bin/sh"}

// agySandboxEnv returns the PATH and SHELL of an agy process, moved so agy's
// own sandbox can exec what they name. shell comes back empty when it was
// empty: agy then runs its own default, as it did before.
func agySandboxEnv(path, shell string) (string, string) {
	agyRootsMu.RLock()
	nixRoot, shellsFile := agyNixRoot, agyShellsFile
	agyRootsMu.RUnlock()
	return agySandboxPATH(path, nixRoot), agySandboxShell(shell, nixRoot, shellsFile)
}

// agySandboxPATH is path with every program folder that resolves into the Nix
// store at its tail, so the system's own folders and every other folder win
// over it first. Such a folder keeps its place among the others, so the order
// of the Nix folders themselves stays, and no folder is dropped: a program the
// sandbox cannot exec is better at the tail than gone.
func agySandboxPATH(path, nixRoot string) string {
	var keep, nix []string
	for _, dir := range filepath.SplitList(path) {
		if nixProgramDir(dir, nixRoot) {
			nix = append(nix, dir)
			continue
		}
		keep = append(keep, dir)
	}
	if len(nix) == 0 {
		return path
	}
	return strings.Join(append(keep, nix...), string(os.PathListSeparator))
}

// nixProgramDir says whether dir is a Nix program folder: the folder itself, or
// its zsh, sh or bash, resolves into the store.
func nixProgramDir(dir, nixRoot string) bool {
	if nixPath(dir, nixRoot) {
		return true
	}
	for _, name := range agyShellNames {
		if nixPath(filepath.Join(dir, name), nixRoot) {
			return true
		}
	}
	return false
}

// agySandboxShell is shell, or the system shell of the same name when shell
// itself resolves into the Nix store. A shell outside the store stays as it is,
// and so does one that is not there: agy's own sandbox says what it can run.
func agySandboxShell(shell, nixRoot, shellsFile string) string {
	if !nixPath(shell, nixRoot) {
		return shell
	}
	name := filepath.Base(shell)
	candidates := append(shellsFileList(shellsFile), agySystemShells...)
	for _, p := range candidates {
		if filepath.Base(p) == name && !nixPath(p, nixRoot) && isExecutableFile(p) {
			return p
		}
	}
	return "/bin/sh"
}

// shellsFileList is the shells named in an OS shell list, in their order. A
// list that is not there names none.
func shellsFileList(path string) []string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var shells []string
	for _, line := range strings.Split(string(b), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			shells = append(shells, line)
		}
	}
	return shells
}

// nixPath says whether path, after its links, is inside the Nix store. A path
// that is not there has no links to follow, so it is not one.
func nixPath(path, nixRoot string) bool {
	if path == "" {
		return false
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	root := strings.TrimSuffix(filepath.Clean(nixRoot), string(os.PathSeparator))
	return real == root || strings.HasPrefix(real, root+string(os.PathSeparator))
}
