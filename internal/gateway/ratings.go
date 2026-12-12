package gateway

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/redact"
)

// A defect found after a worker's hand-back (difficulty calibration, part 4).
// It is kept with the run's facts, never with the task text beyond the
// caller's own one-line note.

const ratingDifficultyDefault = "normal"

type ratingFacts struct {
	runID      int64
	caller     string
	harness    string
	model      string
	effort     string
	difficulty string
}

// workerRatingFacts reads the model, harness and caller of a finished worker.
// The run ID, harness and model come from the latest run. The caller and the
// difficulty come from the first run that has them, because a follow-up run
// after the caller messaged the worker again carries neither. It falls back to
// the worker session while that session is still kept.
func (s *Store) workerRatingFacts(sessionID string) (ratingFacts, bool, error) {
	return workerRatingFactsOn(s.db, sessionID)
}

// workerRatingFactsOn is workerRatingFacts on a database or a transaction.
func workerRatingFactsOn(q deliveryQuerier, sessionID string) (ratingFacts, bool, error) {
	var f ratingFacts
	var model string
	err := q.QueryRow(`SELECT id, harness, model FROM worker_runs
		WHERE session_id = ? ORDER BY id DESC LIMIT 1`, sessionID).Scan(&f.runID, &f.harness, &model)
	found := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return f, false, err
	}
	if found {
		// The first run of the session holds what the task asked for: the
		// caller that started it and the difficulty. A follow-up run after
		// the caller messaged the worker again has neither of its own, and
		// the session row may already be gone after cleanup.
		if err := q.QueryRow(`SELECT caller FROM worker_runs
			WHERE session_id = ? AND caller <> '' ORDER BY id LIMIT 1`, sessionID).Scan(&f.caller); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return f, false, err
		}
		if err := q.QueryRow(`SELECT difficulty FROM worker_runs
			WHERE session_id = ? AND difficulty <> '' ORDER BY id LIMIT 1`, sessionID).Scan(&f.difficulty); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return f, false, err
		}
	}
	var sessionHarness, sessionModel, raw string
	serr := q.QueryRow(`SELECT harness, model, worker FROM sessions WHERE id = ?`, sessionID).Scan(&sessionHarness, &sessionModel, &raw)
	var w protocol.WorkerInfo
	if serr == nil {
		json.Unmarshal([]byte(raw), &w)
		if !found {
			found = strings.TrimSpace(w.Owner) != ""
			f.harness, model = sessionHarness, sessionModel
			f.caller = w.Owner
			f.difficulty = firstNonEmpty(w.DifficultyAsked, w.DifficultyUsed)
		}
		if f.caller == "" {
			f.caller = w.Owner
		}
		if f.harness == "" {
			f.harness = sessionHarness
		}
		if model == "" {
			model = sessionModel
		}
	} else if !errors.Is(serr, sql.ErrNoRows) {
		return f, false, serr
	}
	if !found {
		return f, false, nil
	}
	f.model, f.effort = protocol.SplitModelLevel(model)
	if f.difficulty == "" {
		f.difficulty = ratingDifficultyDefault
	}
	return f, true, nil
}

// AddRating stores one defect reported after a worker's hand-back. Every
// report is accepted and counts again. It comes only from the owner. The note
// is cut to one line and secrets are masked.
func (s *Store) AddRating(f protocol.RateFrame) (protocol.RateResult, error) {
	switch strings.TrimSpace(f.Kind) {
	case protocol.RateKindDefectLater:
		return s.addDefect(f)
	case protocol.RateKindBriefDefect:
		return s.addBriefDefect(f)
	default:
		return protocol.RateResult{}, reject("unknown rating kind %q", f.Kind)
	}
}

// addDefect stores one defect found after the worker's hand-back. There is no
// once-per-worker rule: each report is one defect. It needs a stored finished
// run to attach to, so a worker that has not handed back yet is refused.
func (s *Store) addDefect(f protocol.RateFrame) (protocol.RateResult, error) {
	worker := strings.TrimSpace(f.Worker)
	rater := strings.TrimSpace(f.Rater)
	out := protocol.RateResult{Worker: worker, Kind: protocol.RateKindDefectLater, Severity: f.Severity}
	if worker == "" || rater == "" {
		return out, reject("a defect report needs a worker session and the session that gives it")
	}
	if !protocol.ValidRateSeverity(f.Severity) {
		return out, reject("severity must be 1 to 4, not %d", f.Severity)
	}
	facts, ok, err := s.workerRatingFacts(worker)
	if err != nil {
		return out, err
	}
	if !ok || facts.runID == 0 {
		out.Reason = "the worker has not finished: no hand-back to report a defect on"
		return out, nil
	}
	if facts.caller != rater {
		owner, err := s.sessionOwner(rater)
		if err != nil {
			return out, err
		}
		if !owner {
			out.Reason = "that worker was not started by this session, and the reporter is not the owner"
			return out, nil
		}
	}
	note := redact.Secrets(protocol.CleanRateNote(f.Note))
	var raterModel string
	s.db.QueryRow(`SELECT model FROM sessions WHERE id = ?`, rater).Scan(&raterModel)
	at := s.now().Unix()
	res, err := s.db.Exec(`INSERT INTO worker_defects (run_id, session_id, caller, rater_model, severity, note, at, cause, escape_phase)
		VALUES (?,?,?,?,?,?,?,?,?)`, facts.runID, worker, rater, raterModel, f.Severity, note, at,
		protocol.CauseUnknown, protocol.DefectPhase("", f.Severity))
	if err != nil {
		return out, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return out, err
	}
	if err := s.refreshPicker(); err != nil {
		return out, err
	}
	out.Accepted, out.Defect, out.Model, out.Harness, out.Effort, out.Difficulty, out.At =
		true, id, facts.model, facts.harness, facts.effort, facts.difficulty, at
	return out, nil
}

// addBriefDefect stores one rework caused by a bad brief. It is a worker_defects
// row with blame 'brief', charged to the session that wrote the brief (the
// worker's caller), not to the worker, so the picker's quality data never reads
// it. It names the worker run it caused. Only the caller, or the owner, may
// file one.
func (s *Store) addBriefDefect(f protocol.RateFrame) (protocol.RateResult, error) {
	worker := strings.TrimSpace(f.Worker)
	rater := strings.TrimSpace(f.Rater)
	out := protocol.RateResult{Worker: worker, Kind: protocol.RateKindBriefDefect, Severity: f.Severity}
	if worker == "" || rater == "" {
		return out, reject("a brief defect needs a worker session and the session that reports it")
	}
	if !protocol.ValidRateSeverity(f.Severity) {
		return out, reject("severity must be 1 to 4, not %d", f.Severity)
	}
	facts, ok, err := s.workerRatingFacts(worker)
	if err != nil {
		return out, err
	}
	if !ok || facts.runID == 0 {
		out.Reason = "the worker has not finished: no run to attach the brief defect to"
		return out, nil
	}
	if facts.caller != rater {
		owner, err := s.sessionOwner(rater)
		if err != nil {
			return out, err
		}
		if !owner {
			// A lead may file about a member's brief (the briefing session is
			// the member). Authority uses the same tree check as an order.
			_, above, err := orderAbove(s.db, rater, facts.caller, s.now())
			if err != nil {
				return out, err
			}
			if !above {
				out.Reason = "only the session that wrote the brief, its lead, or the owner may report a brief defect"
				return out, nil
			}
		}
	}
	note := redact.Secrets(protocol.CleanRateNote(f.Note))
	var raterModel string
	s.db.QueryRow(`SELECT model FROM sessions WHERE id = ?`, rater).Scan(&raterModel)
	at := s.now().Unix()
	res, err := s.db.Exec(`INSERT INTO worker_defects (run_id, session_id, caller, rater_model, severity, note, at, blame)
		VALUES (?,?,?,?,?,?,?,'brief')`, facts.runID, worker, facts.caller, raterModel, f.Severity, note, at)
	if err != nil {
		return out, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return out, err
	}
	// No refreshPicker: the worker's quality and the picker read only rows
	// with blame 'worker'.
	if err := s.setWorkerRunCause(worker, protocol.CauseBriefDefect); err != nil {
		return out, err
	}
	out.Accepted, out.BriefDefect, out.Model, out.Harness, out.Effort, out.Difficulty, out.At =
		true, id, facts.model, facts.harness, facts.effort, facts.difficulty, at
	return out, nil
}

// sessionOwner tells whether a session is a machine's owner pseudo-session.
func (s *Store) sessionOwner(sessionID string) (bool, error) {
	var harness string
	err := s.db.QueryRow(`SELECT harness FROM sessions WHERE id = ?`, sessionID).Scan(&harness)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return protocol.IsOwner(harness), nil
}
