package lowprio

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

// SkipIfDenied skips a test on a machine that refuses to change a priority, as
// the macOS sandbox of a coding agent does. CI runs the test.
func SkipIfDenied(t testing.TB) {
	t.Helper()
	cmd := exec.Command("sleep", "5")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	err := syscall.Setpriority(syscall.PRIO_PROCESS, cmd.Process.Pid, Nice)
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skip("priority changes are refused here (agent sandbox)")
	}
}

// UseFakeSystemd lets the code under test call the systemd tools on PATH, as
// if process 1 were init. The test puts fake tools on PATH first, and never
// the real ones.
func UseFakeSystemd(t testing.TB, init string) {
	t.Helper()
	comm := filepath.Join(t.TempDir(), "comm")
	if err := os.WriteFile(comm, []byte(init+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldComm, oldAllow := initComm, allowSystemdInTests
	initComm, allowSystemdInTests = comm, true
	t.Cleanup(func() { initComm, allowSystemdInTests = oldComm, oldAllow })
}
