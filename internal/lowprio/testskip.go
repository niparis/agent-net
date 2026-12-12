package lowprio

import (
	"errors"
	"os/exec"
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
