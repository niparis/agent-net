//go:build darwin

package daemon

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// brokenPS puts a ps that always fails first on PATH, as a sandbox-exec
// profile does to the setuid /bin/ps.
func brokenPS(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ps"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// The process reads of the daemon work when ps cannot run.
func TestProcessReadsWorkWithoutPS(t *testing.T) {
	brokenPS(t)
	self := os.Getpid()
	tok, alive := procToken(self)
	if tok == "" || !alive {
		t.Fatalf("procToken %q alive %v", tok, alive)
	}
	if start := agyProcessStart(self); startToken(start) != tok {
		t.Errorf("agyProcessStart %q, token %q", start, tok)
	}
	if id := procStartID(self); id != strings.ReplaceAll(tok, " ", "_") {
		t.Errorf("procStartID %q, token %q", id, tok)
	}
	if got := procCmdline(self); got != strings.Join(os.Args, " ") {
		t.Errorf("procCmdline %q", got)
	}
	if got := procExe(self); filepath.Base(got) != filepath.Base(os.Args[0]) {
		t.Errorf("procExe %q, args[0] %q", got, os.Args[0])
	}
	if !slices.Contains(osProcessList(), self) {
		t.Error("osProcessList misses this process")
	}
	v, err := readProcView(self)
	if err != nil {
		t.Fatal(err)
	}
	if v.UID != os.Geteuid() || v.PPID != os.Getppid() || v.Token != tok || v.Zombie || v.Started.IsZero() || !strings.Contains(v.Command, os.Args[0]) {
		t.Errorf("view %+v", v)
	}

	// A child that has ended and is not waited for is a zombie: it has a
	// token, but it is not alive. Once waited for, it is gone.
	child := exec.Command("/usr/bin/true")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	pid := child.Process.Pid
	eventually(t, "child ended", func() bool { _, alive := procToken(pid); return !alive })
	if tok, _ := procToken(pid); tok == "" {
		t.Error("a zombie has no token")
	}
	if v, err := readProcView(pid); err != nil || !v.Zombie {
		t.Errorf("zombie view %+v err %v", v, err)
	}
	child.Wait()
	if tok, alive := procToken(pid); tok != "" || alive {
		t.Errorf("ended child: token %q alive %v", tok, alive)
	}
	if _, err := readProcView(pid); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ended child view err %v", err)
	}
	if agyProcessStart(pid) != "" {
		t.Error("ended child has a start time")
	}
}

// The start time read from the kernel has the words `ps -o lstart=` prints,
// so the tokens an older daemon saved still match.
func TestKinfoStartMatchesPS(t *testing.T) {
	cmd := exec.Command("ps", "-o", "lstart=", "-p", "1")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("ps cannot run here (a sandbox blocks the setuid /bin/ps): %v", err)
	}
	kp, _ := kinfoProc(1)
	if kp == nil {
		t.Fatal("no kernel record of launchd")
	}
	if got, want := kinfoStart(kp), strings.TrimSpace(string(out)); got != want {
		t.Fatalf("kernel %q, ps %q", got, want)
	}
}
