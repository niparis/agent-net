package protocol

// A start has no running worker yet: it is being judged or launched, it waits
// in the gateway's queue, its machine is still starting it, or it failed.
// agent_workers_find lists these so a caller can see them and cancel them.

// The states of a start without a worker.
const (
	StartJudging = "judging"
	StartQueued  = "queued"
	// StartStarting is a launched start whose worktree is still being checked
	// out, or whose task is on the way.
	StartStarting = "starting"
	StartFailed   = "failed"
)

const (
	// MethodPendingStarts is the daemon method that lists them: its own starts
	// being judged, joined with what the gateway holds.
	MethodPendingStarts = "pending_starts"
	// FrameQueryStarts asks the gateway for the starts it holds.
	FrameQueryStarts = "query.starts"
)

// PendingStart is one start without a worker.
type PendingStart struct {
	// ID is what agent_worker_stop takes: the start id (a_...) when the daemon
	// that answered the start knows it, else the queue id (q_...) or, for a
	// starting one, the worker's session id.
	ID string `json:"id"`
	// StartID and SessionID let that daemon match a gateway record to its own.
	StartID   string `json:"start_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	State     string `json:"state"`
	Owner     string `json:"owner"`
	Project   string `json:"project"`
	Harness   string `json:"harness"`
	Model     string `json:"model,omitempty"`
	Title     string `json:"title"`
	// Position is the place in the queue of a queued start, from 1.
	Position int `json:"position,omitempty"`
	// Reason is why a queued start waits, or why a failed one did not start.
	Reason string `json:"reason,omitempty"`
	// At is when it was asked for, or when it failed, in Unix seconds.
	At int64 `json:"at"`
}

// PendingStarts answers MethodPendingStarts and FrameQueryStarts.
type PendingStarts struct {
	Starts []PendingStart `json:"starts"`
	// Unread says why the daemon could not read the gateway's starts. Starts
	// then holds only what the daemon knows itself.
	Unread string `json:"unread,omitempty"`
}
