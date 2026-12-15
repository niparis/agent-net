package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// agyProofLaunchdPATH is the PATH of the daemon's launchd agent on this
// machine, read from its plist by the proof script, so the frame shows the PATH
// agy really inherits rather than a terminal's.
const agyProofLaunchdPATH = "/usr/bin:/bin:/usr/sbin:/sbin"

// agyProofPrograms are the programs agy runs for a command and the shells it
// runs them with.
var agyProofPrograms = []string{"zsh", "sh", "git", "python3"}

// TestAgySandboxEnvRealFrame prints the PATH and SHELL an agy session gets on
// this machine, before and after the fix, from the real login shell PATH, the
// real /etc/shells and the real Nix store. Each program is resolved as agy
// would resolve it, with the folder that would exec it. The Mac proof run of
// scripts/agy-sandbox-env-proof.sh keeps these frames.
func TestAgySandboxEnvRealFrame(t *testing.T) {
	home, shell := os.Getenv("AGENT_NET_PROOF_HOME"), os.Getenv("AGENT_NET_PROOF_SHELL")
	if !filepath.IsAbs(home) || !filepath.IsAbs(shell) {
		t.Skip("set AGENT_NET_PROOF_HOME and AGENT_NET_PROOF_SHELL to print the real agy environment (scripts/agy-sandbox-env-proof.sh)")
	}
	t.Setenv("HOME", home)
	t.Setenv("SHELL", shell)
	daemonPATH := os.Getenv("AGENT_NET_PROOF_PATH")
	if daemonPATH == "" {
		daemonPATH = agyProofLaunchdPATH
	}
	t.Setenv("PATH", daemonPATH)
	d := commitTestDaemon(t)

	cases := []struct {
		steps int
		label string
		path  string
	}{
		{1, "the login shell PATH the daemon reads", d.sessionSearchPATH()},
		{3, "the daemon PATH alone, when the login shell cannot tell", mergePATH("", daemonPATH)},
	}
	for _, c := range cases {
		after, afterShell := agySandboxEnv(c.path, shell)
		t.Logf("frame 120x34, step %d: %s, today\n%s\nSHELL=%s\n%s",
			c.steps, c.label, c.path, shell, agyResolutions(c.path, agyProofPrograms))
		t.Logf("frame 120x34, step %d: %s, with the fix\n%s\nSHELL=%s\n%s",
			c.steps+1, c.label, after, afterShell, agyResolutions(after, agyProofPrograms))
	}
	if agySandboxShell(shell, agyNixRoot, agyShellsFile) == shell {
		t.Logf("SHELL did not need to change")
	}
}

// agyResolutions says where each program resolves under path, as agy's shell
// would find it, and whether that file is in the Nix store.
func agyResolutions(path string, names []string) string {
	var b strings.Builder
	for _, name := range names {
		found := "not found"
		for _, dir := range filepath.SplitList(path) {
			p := filepath.Join(dir, name)
			if !isExecutableFile(p) {
				continue
			}
			real, err := filepath.EvalSymlinks(p)
			if err != nil {
				real = p
			}
			found = p + " -> " + real
			if nixPath(real, agyNixRoot) {
				found += " (in the Nix store)"
			}
			break
		}
		b.WriteString(name + " -> " + found + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}
