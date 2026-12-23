package lowprio

import (
	"bufio"
	"os/exec"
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
