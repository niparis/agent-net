package lowprio

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// startGroup starts a shell that leads its own process group, with one child,
// and returns both process IDs.
func startGroup(t *testing.T) (leader, child int) {
	t.Helper()
	cmd := exec.Command("sh", "-c", "sleep 30 & echo $!; wait")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	child, err = strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid, child
}

func TestLowerLowersTheWholeProcessGroup(t *testing.T) {
	SkipIfDenied(t)
	leader, child := startGroup(t)
	Lower(leader)
	for _, pid := range []int{leader, child} {
		if nice, err := NiceOf(pid); err != nil || nice != Nice {
			t.Errorf("process %d has nice %d (%v), want %d", pid, nice, err, Nice)
		}
	}
}

// sliceCalls runs moveToSlice with fake systemd tools on a machine whose
// process 1 is init, and returns what it asked them.
func sliceCalls(t *testing.T, init string, pid int) string {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	for _, tool := range []string{"systemctl", "busctl"} {
		script := "#!/bin/sh\necho " + tool + " \"$@\" >> '" + calls + "'\n"
		if err := os.WriteFile(filepath.Join(dir, tool), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	comm := filepath.Join(dir, "comm")
	if err := os.WriteFile(comm, []byte(init+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := initComm
	initComm = comm
	t.Cleanup(func() { initComm = old })
	t.Setenv("PATH", dir)
	moveToSlice(pid)
	raw, err := os.ReadFile(calls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(raw)
}

func TestMoveToSliceAsksUserSystemd(t *testing.T) {
	calls := sliceCalls(t, "systemd", 4242)
	for _, want := range []string{
		"systemctl --user set-property --runtime " + Slice + " CPUWeight=1 IOWeight=1",
		"PIDs au 1 4242 Slice s " + Slice,
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("calls lack %q:\n%s", want, calls)
		}
	}
}

func TestMoveToSliceLeavesSandboxProcessNumbersAlone(t *testing.T) {
	if calls := sliceCalls(t, "bwrap", 4242); calls != "" {
		t.Errorf("systemd was given a process number of a sandbox:\n%s", calls)
	}
}
