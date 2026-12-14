package protocol

import (
	"regexp"
	"strings"
)

// The model track record (decision 0022, step 5b). The gateway counts the
// runs its machines report, per harness and model. The record is shown where a
// model is chosen: in agent_machines_find and in the agent_worker_start result.

// TrackRecordDays is the read window of the track record and the calibration.
// The gateway keeps worker runs for ever by default; this only limits which
// runs are counted.
const TrackRecordDays = 30

// Outcomes of a worker run in the track record. Complete, partial, failed and
// timed out decide how the model did. Stopped and infra are neutral and
// counted apart: they do not describe the model's performance.
const (
	OutcomeComplete = "complete"
	OutcomePartial  = "partial"
	OutcomeFailed   = "failed"
	OutcomeTimedOut = "timed_out"
	OutcomeStopped  = "stopped"
	OutcomeInfra    = "infra"
)

// WorkerEvidence is measured before the daemon saves unfinished work. Nil
// evidence means no usable worktree measurement (including older daemons).
type WorkerEvidence struct {
	FilesChanged int   `json:"files_changed"`
	LinesChanged int   `json:"lines_changed"`
	Complete     *bool `json:"complete"`
	RunSeconds   int64 `json:"run_seconds"`
	EarlyQuit    bool  `json:"early_quit"`
}

// WorkerRun is one ended worker as the gateway counts it.
type WorkerRun struct {
	RunGeneration int             `json:"run_generation,omitempty"`
	Complete      *bool           `json:"complete,omitempty"`
	Evidence      *WorkerEvidence `json:"evidence,omitempty"`
	NodeID        string          `json:"node_id"`
	SessionID     string          `json:"session_id,omitempty"`
	// TaskID is the root session for a continued worker, or empty for a root.
	TaskID  string `json:"task_id,omitempty"`
	Harness string `json:"harness"`
	Model   string `json:"model,omitempty"`
	Outcome string `json:"outcome"`
	// StartedAt and EndedAt are unix seconds.
	StartedAt int64 `json:"started_at,omitempty"`
	EndedAt   int64 `json:"ended_at"`
	// RunSeconds is how long the worker ran. 0 when the start is unknown.
	RunSeconds int64 `json:"run_seconds,omitempty"`
	// Continue and Fix count the messages the caller sent after this run
	// began, after a hand-back with complete:no and complete:yes.
	Continue int `json:"continue,omitempty"`
	Fix      int `json:"fix,omitempty"`
	Midrun   int `json:"midrun,omitempty"`
	// AutoContinue counts the continues the daemon sent itself, which cost
	// the caller no rework.
	AutoContinue int `json:"auto_continue,omitempty"`
	// Caller is the session that started the worker, and Difficulty is the
	// level it asked for. The gateway keeps them on the run so the
	// difficulty calibration still has them after the worker session is
	// cleaned. CallerSessionID is the caller's session ID, kept so the owner
	// view can show the caller's name and machine after that session is gone.
	Caller          string   `json:"caller,omitempty"`
	CallerSessionID string   `json:"caller_session_id,omitempty"`
	Difficulty      string   `json:"difficulty,omitempty"`
	DifficultyUsed  string   `json:"difficulty_used,omitempty"`
	Touches         []string `json:"touches,omitempty"`
	// Cause is the recorded reason for a failure or for rework after the run:
	// one of the Cause constants (decision 0145). Empty is an older machine.
	Cause string `json:"cause,omitempty"`
}

// TrackRecord is what the gateway learned about one harness and model.
type TrackRecord struct {
	EarlyQuits       int    `json:"early_quits"`
	Harness          string `json:"harness"`
	Model            string `json:"model,omitempty"`
	Runs             int    `json:"runs"`
	Complete         int    `json:"complete"`
	Partial          int    `json:"partial"`
	Failed           int    `json:"failed"`
	TimedOut         int    `json:"timed_out"`
	Stopped          int    `json:"stopped"`
	Infra            int    `json:"infra"`
	Continue         int    `json:"continue,omitempty"`
	Fix              int    `json:"fix,omitempty"`
	AutoContinue     int    `json:"auto_continue,omitempty"`
	MedianRunSeconds int64  `json:"median_run_seconds,omitempty"`
	// Resumable is true when a harness can open an ended session again.
	Resumable bool `json:"resumable"`
}

// ProviderQuotaRefusal recognizes provider quota and rate refusals, not general errors.
func ProviderQuotaRefusal(detail string) bool {
	detail = strings.ToLower(detail)
	for _, marker := range []string{"http 429", "status 429", "resource_exhausted", "quota reached", "rate limit", "rate_limit", "too many requests", "at capacity", "overloaded", "usage limit", "usage_limit", "session limit", "credit balance"} {
		if strings.Contains(detail, marker) {
			return true
		}
	}
	return false
}

var providerServerError = regexp.MustCompile(`(?i)\b(?:http(?: status)?|status(?: code)?)[: ]+5[0-9][0-9]\b`)

// WorkerOutcomeDetail classifies infrastructure failures without changing hand-backs.
func WorkerOutcomeDetail(reason, status string, complete *bool, detail string) string {
	if reason == StopLost || reason == StopStartFails {
		return OutcomeInfra
	}
	if (reason == StopModelFails || reason == StopRunFailed) && (ProviderQuotaRefusal(detail) || ModelAuthFailure(detail) || providerServerError.MatchString(detail) || strings.Contains(strings.ToLower(detail), "timed out waiting for response headers") || strings.Contains(strings.ToLower(detail), "provider timeout")) {
		return OutcomeInfra
	}
	return WorkerOutcome(reason, status, complete)
}

// WorkerOutcome maps why a worker ended and its hand-back to an outcome. A
// worker that says complete:false counts as partial, whatever its status.
func WorkerOutcome(reason, status string, complete *bool) string {
	// A hand-back carries the worker's own status and complete flag, so it
	// decides the outcome before the reason does.
	if complete != nil {
		if !*complete {
			return OutcomePartial
		}
		switch status {
		case StatusDone:
			return OutcomeComplete
		case StatusBlocked, StatusFailed:
			return OutcomeFailed
		}
	}
	// These reasons say nothing about the model, whatever status the daemon
	// put on the notice: the owner stopped it, the daemon lost it at a
	// restart (the owner is told "failed"), the owner went away, or it never
	// ran the task.
	switch reason {
	case StopRequested, StopOwnerGone:
		return OutcomeStopped
	case StopLost, StopStartFails:
		return OutcomeInfra
	case StopIdle, StopMaxAge:
		return OutcomeTimedOut
	}
	switch status {
	case StatusDone:
		return OutcomeComplete
	case StatusBlocked, StatusFailed:
		return OutcomeFailed
	}
	switch reason {
	case StopHandback:
		// A daemon from before the complete field sends no status: its
		// hand-back counted as complete.
		return OutcomeComplete
	}
	return OutcomeFailed
}

// HarnessCanResume tells whether a harness can open an ended session again.
// Pi cannot: its rpc mode has no resume.
func HarnessCanResume(harness string) bool { return harness != "pi" }
