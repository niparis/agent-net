package gateway

import "runtime"

// readPoolMax is the most read connections the store opens (decision 0110). The
// pool has min(readPoolMax, GOMAXPROCS) of them; 0 turns the pool off, so every
// read runs on the writer (tests and benchmarks).
var readPoolMax = 4

// readPoolSize is how many read connections to open.
func readPoolSize() int {
	n := min(readPoolMax, runtime.GOMAXPROCS(0))
	if readPoolMax > 0 && n < 1 {
		n = 1
	}
	return max(n, 0)
}
