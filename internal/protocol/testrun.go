package protocol

// Local test slots. A merger asks the daemon for the machine's one test slot
// before it runs a suite, so suites obey the same machine admission as
// workers and only one runs at a time per machine.

// OpTestSlot is the local socket method that asks for a test slot.
const OpTestSlot = "test_slot"

// OpTestRun is the local socket method that records a suite that test-run
// finished. The daemon fills the session and HEAD commit before it sends it on.
const OpTestRun = "test_run"

// FrameNodeTestRun is the daemon's report of one finished suite to the gateway.
const FrameNodeTestRun = "node.test_run"

// TestRunNotClaimed is the gateway's answer when a run cannot be tied to a
// change because the session holds no claimed test step.
const TestRunNotClaimed = "not recorded: no claimed test step"

// TestRunResult answers a recorded run. Recorded is false when the gateway
// kept nothing, and Note says why in one short line.
type TestRunResult struct {
	Recorded bool   `json:"recorded"`
	Note     string `json:"note,omitempty"`
}

// TestRun is one suite that agent-net test-run started: what it ran, where,
// the HEAD commit, how it ended, and who ran it. It holds no output. The
// gateway stores it with the change whose test step the session claims.
type TestRun struct {
	RunID      string `json:"run_id,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	Command    string `json:"command"`
	Cwd        string `json:"cwd,omitempty"`
	HeadCommit string `json:"head_commit,omitempty"`
	ExitCode   int    `json:"exit_code"`
	// DurationMS is how long the command ran, in milliseconds.
	DurationMS int64 `json:"duration_ms"`
	// StartedAt is Unix seconds when the command started.
	StartedAt int64 `json:"started_at"`
}

// Slot classes for local test/work slots. Gate slots drain workers and jump
// ahead of heavy waiters; heavy slots are exclusive against gate and heavy
// while counting as normal worker load.
const (
	SlotClassGate  = "gate"
	SlotClassHeavy = "heavy"
)

// TestSlotRequest asks for the machine's test slot. Cwd is the folder the
// suite runs in; it names the repo whose merger.test_timeout applies.
type TestSlotRequest struct {
	Cwd string `json:"cwd,omitempty"`
	// Class is "gate" or "heavy". Empty means "gate": an older test-run
	// sends no class, and its suite must still drain workers.
	Class    string   `json:"class,omitempty"`
	Requires []string `json:"requires,omitempty"`
	// Resume says the suite is already running and held the slot on a daemon
	// that restarted. The new daemon gives the slot back to it at once, with
	// the Parallel count it had, if no other suite holds it. A suite that runs
	// must not wait in a queue.
	Resume   bool `json:"resume,omitempty"`
	Parallel int  `json:"parallel,omitempty"`
}

// TestSlotResult answers a test slot request. Admitted is false while another
// suite runs; Position is the caller's place in the queue, 1 first. Parallel
// is the number of packages to build or test at once. TimeoutSeconds is the
// wall-clock limit from merger.test_timeout. Rejected is true when the request
// cannot be satisfied on this machine (for example, missing required tags or an
// unknown class) so the caller should fail without waiting.
type TestSlotResult struct {
	Admitted       bool   `json:"admitted"`
	Position       int    `json:"position,omitempty"`
	Parallel       int    `json:"parallel,omitempty"`
	TimeoutSeconds int64  `json:"timeout_seconds,omitempty"`
	Hostname       string `json:"hostname,omitempty"`
	Reason         string `json:"reason,omitempty"`
	Class          string `json:"class,omitempty"`
	Rejected       bool   `json:"rejected,omitempty"`
}
