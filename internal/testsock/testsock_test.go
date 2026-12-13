package testsock

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// run reports whether the body after Skip ran.
func run(t *testing.T) (reached bool) {
	t.Helper()
	t.Run("probe", func(t *testing.T) {
		Skip(t)
		reached = true
	})
	return reached
}

func TestSkipOnlyWithEnv(t *testing.T) {
	t.Setenv(LogEnv, "") // an outer script run must not count this test's own skip
	t.Setenv(Env, "")
	if !run(t) {
		t.Fatal("Skip skipped without the env var")
	}
	t.Setenv(Env, "1")
	if run(t) {
		t.Fatal("Skip did not skip with the env var")
	}
}

func TestSkipLogsTheTestName(t *testing.T) {
	log := filepath.Join(t.TempDir(), "skipped")
	t.Setenv(Env, "1")
	t.Setenv(LogEnv, log)
	run(t)
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(b)); got != "TestSkipLogsTheTestName/probe" {
		t.Fatalf("log = %q, want the skipped test name", got)
	}
}

// A worker's TMPDIR is long, and t.TempDir adds the test name to it, so a
// socket there passes the 104-byte macOS limit. Path must use a short folder
// instead and the result must bind.
func TestPathFitsTheLimitWithALongTmpdir(t *testing.T) {
	short, err := os.MkdirTemp("", "r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(short) })
	old := roots
	roots = []string{short}
	t.Cleanup(func() { roots = old })

	long := filepath.Join(short, strings.Repeat("x", 60))
	if err := os.MkdirAll(long, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", long)

	path := Path(t, "d.sock")
	if len(path) > 103 {
		t.Fatalf("socket path is %d bytes, want at most 103: %s", len(path), path)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("bind %s: %v", path, err)
	}
	ln.Close()
}
