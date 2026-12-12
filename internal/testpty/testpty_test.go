package testpty

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeTB records what skip does, so a test can see a skip without skipping.
type fakeTB struct {
	name    string
	skipped bool
	reason  string
}

func (f *fakeTB) Helper()      {}
func (f *fakeTB) Name() string { return f.name }
func (f *fakeTB) Skip(args ...any) {
	f.skipped = true
	if len(args) > 0 {
		f.reason = fmt.Sprint(args[0])
	}
}

// Skip does nothing unless the script's gate variable is set, and with it the
// test skips with the counted reason and writes its name to the skip log.
func TestSkipOnlyWhenTheEnvIsSet(t *testing.T) {
	t.Setenv(Env, "")
	t.Setenv(LogEnv, "")
	open := &fakeTB{name: "TestOpen"}
	skip(open)
	if open.skipped {
		t.Fatalf("skip skipped without %s=1", Env)
	}

	log := filepath.Join(t.TempDir(), "skipped")
	t.Setenv(Env, "1")
	t.Setenv(LogEnv, log)
	gated := &fakeTB{name: "TestGated"}
	skip(gated)
	if !gated.skipped {
		t.Fatalf("skip did not skip with %s=1", Env)
	}
	if gated.reason != Reason {
		t.Fatalf("reason %q, want %q", gated.reason, Reason)
	}
	written, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(written); got != "TestGated\n" {
		t.Fatalf("skip log %q, want %q", got, "TestGated\n")
	}
}

// refusedOpen is what a sandbox's openpty returns: a permission error.
func refusedOpen() (*os.File, *os.File, error) {
	return nil, nil, &os.PathError{Op: "open", Path: "/dev/ptmx", Err: fs.ErrPermission}
}

const refusedChild = "TESTPTY_REFUSED_PTY_CHILD"

// Without the gate, a test that opens a pty sees the refusal and fails, so CI
// cannot hide a real openpty regression as a skip. The child runs the same
// body in its own test binary, because a failing subtest would fail the parent.
func TestSkipWithoutTheEnvLetsARefusedOpenptyFailTheTest(t *testing.T) {
	if os.Getenv(refusedChild) == "1" {
		Skip(t)
		if _, _, err := refusedOpen(); err != nil {
			t.Fatalf("openpty: %v", err)
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestSkipWithoutTheEnvLetsARefusedOpenptyFailTheTest$")
	cmd.Env = append(withoutEnv(os.Environ(), Env), refusedChild+"=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("the child passed; a refused openpty must fail the test:\n%s", out)
	}
	if !strings.Contains(string(out), "openpty: open /dev/ptmx: permission denied") {
		t.Fatalf("the child did not report the refusal:\n%s", out)
	}
}

// withoutEnv returns env without the named variable.
func withoutEnv(env []string, name string) []string {
	out := env[:0]
	for _, kv := range env {
		if !strings.HasPrefix(kv, name+"=") {
			out = append(out, kv)
		}
	}
	return out
}
