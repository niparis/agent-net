package lowprio

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Slice is the systemd user slice of the heavy work. The "app-" prefix puts it
// inside app.slice, beside the service of the gateway, where the two weights
// are compared.
const Slice = "app-agentnetworkers.slice"

// initComm names the program of process 1.
var initComm = "/proc/1/comm"

// moveToSlice moves a process into a scope of its own in Slice, through the
// user's systemd. A nice value only ranks processes inside one cgroup, and the
// gateway has its own. Where there is no user systemd, or the process is
// outside what it manages, a call fails and the process stays where it is.
//
// A sandbox with process numbers of its own (bwrap) is left alone: systemd
// would take pid for another process. Process 1 is not systemd there.
//
// The weights are set at run time and not in a unit file, so that machines set
// up by an older version get them too.
func moveToSlice(pid int) {
	if comm, err := os.ReadFile(initComm); err != nil || strings.TrimSpace(string(comm)) != "systemd" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if exec.CommandContext(ctx, "systemctl", "--user", "set-property", "--runtime", Slice, "CPUWeight=1", "IOWeight=1").Run() != nil {
		return
	}
	// A call to systemd moves a running process; systemd-run could only wrap
	// the command, which would not reach a process another program started.
	scope := fmt.Sprintf("agentnet-%d-%d.scope", pid, time.Now().UnixNano())
	_ = exec.CommandContext(ctx, "busctl", "--user", "call",
		"org.freedesktop.systemd1", "/org/freedesktop/systemd1", "org.freedesktop.systemd1.Manager",
		"StartTransientUnit", "ssa(sv)a(sa(sv))", scope, "fail",
		"3", "PIDs", "au", "1", strconv.Itoa(pid), "Slice", "s", Slice, "CollectMode", "s", "inactive-or-failed",
		"0").Run()
}
