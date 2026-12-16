package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// tmpdirProbeEnv names the file TestTMPDIRProbe writes its temp dir to. Only the
// test binary that TestTMPDIRSymlinkAgreesWithResolvedPaths starts sets it.
const tmpdirProbeEnv = "AGENT_NET_TMPDIR_PROBE_OUT"

// resolveTempDirs makes the temp folders of the test binary paths without
// symlinks. On macOS /tmp is a link to /private/tmp, and a sandbox's TMPDIR can
// be /tmp/claude-501. t.TempDir is made under GOTMPDIR when it is set, and under
// TMPDIR otherwise. The tests compare those paths with the ones the daemon and
// the fake harnesses report, which are resolved, so an unresolved folder never
// matched. Each folder that cannot be resolved is left alone, and its test fails
// on its own path.
func resolveTempDirs() {
	if real, err := filepath.EvalSymlinks(os.TempDir()); err == nil {
		os.Setenv("TMPDIR", real)
	}
	if dir := os.Getenv("GOTMPDIR"); dir != "" {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			os.Setenv("GOTMPDIR", real)
		}
	}
}

// TestTMPDIRSymlinkAgreesWithResolvedPaths runs this test binary with TMPDIR and
// GOTMPDIR set to a symlink, as a Mac worker's sandbox does, and checks that the
// temp dir of the child's tests is the resolved folder. A child process is used
// because the temp folders are read once, when the test binary starts.
func TestTMPDIRSymlinkAgreesWithResolvedPaths(t *testing.T) {
	real := filepath.Join(t.TempDir(), "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "probe")
	cmd := exec.Command(os.Args[0], "-test.run=^TestTMPDIRProbe$", "-test.count=1")
	cmd.Env = append(os.Environ(), "TMPDIR="+link, "GOTMPDIR="+link, tmpdirProbeEnv+"="+out)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the probe run failed: %v\n%s", err, b)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(got), want+string(filepath.Separator)) {
		t.Fatalf("the probe's temp dir is %s, want a folder under the resolved %s", got, want)
	}
}

// TestTMPDIRProbe writes the temp dir of a test binary started with TMPDIR set
// to a symlink. A normal run skips it.
func TestTMPDIRProbe(t *testing.T) {
	out := os.Getenv(tmpdirProbeEnv)
	if out == "" {
		t.Skip("started by TestTMPDIRSymlinkAgreesWithResolvedPaths")
	}
	if err := os.WriteFile(out, []byte(t.TempDir()), 0o600); err != nil {
		t.Fatal(err)
	}
}
