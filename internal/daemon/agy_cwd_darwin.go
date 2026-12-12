//go:build darwin

package daemon

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func agyProcessCwd(pid int) string {
	// lsof can take seconds on a loaded Mac, and an unread folder leaves a
	// live agy unregistered.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "lsof", "-a", "-p", strconv.Itoa(pid), "-d", "cwd", "-Fn").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "n/") {
			return line[1:]
		}
	}
	return ""
}

// agyProcessStart is the start time of the process in the words of
// `ps -o lstart=`, read from the kernel.
func agyProcessStart(pid int) string {
	if kp, gone := kinfoProc(pid); kp != nil {
		return kinfoStart(kp)
	} else if gone {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
