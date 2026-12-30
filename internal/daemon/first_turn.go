package daemon

import (
	"context"
	"fmt"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/redact"
)

// NoteTurn takes the newest answered turn of a session from its adapter. Every
// poll reports it again, so only a change is recorded. A failed turn shows as
// the session's turn error (limits.go) and the next answer clears it. When the
// provider refuses the model on the first turn, the session can never work: the
// start that made it is a failed start. A worker's failed turn is the worker
// check's business.
func (d *Daemon) NoteTurn(harness, nativeID string, t TurnEnd) {
	d.mu.Lock()
	ls := d.sessions[key(harness, nativeID)]
	if ls == nil || ls.info.Worker != nil {
		d.mu.Unlock()
		return
	}
	start, known := d.lastLaunchLocked(ls.sessionID)
	shown, shownAt := ls.turnError, ls.turnErrorAt
	d.mu.Unlock()
	// The error of an earlier run is still the newest entry after a resume. It
	// says nothing about this run, which may have another model.
	if known && t.Error != "" && !t.At.After(start.LaunchedAt) {
		t = TurnEnd{}
	}
	if t.Error == "" {
		if shown != "" {
			d.turnSucceeded(ls)
		}
		return
	}
	if shown == "" || shownAt != t.At.Unix() {
		d.turnFailedAt(ls, t.Error, t.At)
	}
	if known && t.First && t.ModelRefused {
		d.failRefusedStart(ls, start, t.Error)
	}
}

// lastLaunchLocked is the newest start or resume of the session by this daemon.
// The caller holds d.mu.
func (d *Daemon) lastLaunchLocked(sessionID string) (last protocol.StartedSession, ok bool) {
	if sessionID == "" {
		return last, false
	}
	for _, r := range d.startedSessions {
		if (r.SessionID == sessionID || r.Resumes == sessionID) && !r.LaunchedAt.IsZero() && (!ok || r.LaunchedAt.After(last.LaunchedAt)) {
			last, ok = r, true
		}
	}
	return last, ok
}

// failRefusedStart ends a session whose first turn the provider refused for its
// model, and reports its start as failed, as a start that never came up. The
// conversation and its Agent stay, so a resume with another model repairs it.
// The stop counts as asked for: no message wakes the session on the same model.
func (d *Daemon) failRefusedStart(ls *localSession, r protocol.StartedSession, text string) {
	d.mu.Lock()
	// A start still coming up is taken at a later poll. A session the owner runs
	// in a terminal is not agent-net's to end.
	if r.Status != "started" || ls.startRefused || ls.info.Mode != protocol.ModeBackground {
		d.mu.Unlock()
		return
	}
	ls.startRefused = true
	r.SessionID = ls.sessionID
	d.mu.Unlock()
	model := "its default model"
	if r.Model != "" {
		model = "the model " + r.Model
	}
	r.Status, r.ErrorCode = "failed", protocol.StartErrorModelRefused
	r.EnterPlan, r.EnterNote = nil, ""
	r.Error = fmt.Sprintf("the first turn failed because the provider refused %s: %s Session %s is stopped. Resume it with another model, or start a new one.",
		model, protocol.CleanWaitingText(redact.Secrets(text)), r.SessionID)
	// The adapter's poll must not wait: the stop takes the lock discovery holds.
	d.goBackground(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := d.sessionStopLocal(ctx, r.SessionID); err != nil {
			d.Logf("session start %s: could not stop the session with the refused model: %v", r.ID, err)
		}
		// The start was already shown as started, so nobody polls it any more.
		d.startFailed(r, true)
		d.recordStartedSession(r)
	})
}
