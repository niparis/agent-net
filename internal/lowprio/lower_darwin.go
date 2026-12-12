package lowprio

import (
	"os/exec"
	"sync"
)

const taskpolicy = "/usr/sbin/taskpolicy"

// "throttle" is the macOS disk policy that gives way to other disk users. It
// is not the background class, which would also hold the work to the
// efficiency cores of an idle machine.
var throttleArgs = []string{"-d", "throttle"}

var canThrottle = sync.OnceValue(func() bool {
	return exec.Command(taskpolicy, append(throttleArgs, "/usr/bin/true")...).Run() == nil
})

func argv(bin string, args []string) (string, []string) {
	// A missing program keeps its own start error.
	path, err := exec.LookPath(bin)
	if err != nil || !canThrottle() {
		return bin, args
	}
	return taskpolicy, append(append(append([]string{}, throttleArgs...), path), args...)
}

func lowerPlatform(int, bool) {}
