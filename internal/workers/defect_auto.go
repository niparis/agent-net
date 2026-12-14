package workers

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/redact"
)

// Defects that agent-net records by itself (decision 0103). The gateway knows
// each change's origin worker, so it does not wait for an agent to remember
// a defect found later:
//
//   - a failed verify after merge: severity 3, or fields.severity of the report;
//   - a failed test before merge: severity 1, once per revision, never for a
//     failure the merger marks as a flake (fields.flake=yes);
//   - a fix of a shipped change (worker_start or agent_change_submit with
//     fixes): severity fixes_severity, default 2, once per fixed change.
//
// A failed accept or review is normal iteration and records nothing.

const (
	AutoDefectVerify = "verify"
	AutoDefectTest   = "test"
	AutoDefectFix    = "fix"

	AutoDefectVerifySeverity = 3
	AutoDefectTestSeverity   = 1
	AutoDefectFixSeverity    = 2

	// AutoDefectManualWindow is how long a defect filed by hand hides an
	// automatic one for the same worker.
	AutoDefectManualWindow = time.Hour
)

var AutoDefectWhy = map[string]string{
	AutoDefectVerify: "verify failed",
	AutoDefectTest:   "test failed",
	AutoDefectFix:    "fixed by a later change",
}

// autoDefect is one defect agent-net found in the delivery steps. Revision is
// 0 for a fix, which counts once per change.
type AutoDefect struct {
	ChangeID string
	Kind     string
	Revision int
	Worker   string
	Severity int
	Note     string
	Cause    string
	Step     string
}

// addAutoDefect stores d in tx, unless the same failure is already recorded or
// the caller filed a defect for this worker by hand in the last hour. It
// logs what it records and reports whether it did; the caller refreshes the
// quality data after the commit.
func (s *Store) AddAutoDefect(tx *sql.Tx, d AutoDefect) (bool, error) {
	worker := strings.TrimSpace(d.Worker)
	if worker == "" || !protocol.ValidRateSeverity(d.Severity) {
		return false, nil
	}
	var n int
	var err error
	if d.Kind == AutoDefectFix {
		err = tx.QueryRow(`SELECT COUNT(*) FROM worker_defects WHERE auto_change_id=?`, d.ChangeID).Scan(&n)
	} else {
		err = tx.QueryRow(`SELECT COUNT(*) FROM worker_defects WHERE auto_change_id=? AND auto_kind=? AND auto_revision=?`, d.ChangeID, d.Kind, d.Revision).Scan(&n)
	}
	if err != nil || n > 0 {
		return false, err
	}
	now := s.now()
	if err := tx.QueryRow(`SELECT COUNT(*) FROM worker_defects WHERE session_id=? AND at>=? AND blame='worker'
		AND auto_change_id IS NULL`, worker, now.Add(-AutoDefectManualWindow).Unix()).Scan(&n); err != nil || n > 0 {
		return false, err
	}
	facts, ok, err := workerRatingFactsOn(tx, worker)
	if err != nil || !ok {
		return false, err
	}
	note := redact.Secrets(protocol.CleanRateNote(d.Note))
	if note == "" {
		note = AutoDefectWhy[d.Kind]
	}
	_, err = tx.Exec(`INSERT INTO worker_defects
		(run_id, session_id, caller, rater_model, severity, note, at, cause, escape_phase,
		 auto_change_id, auto_kind, auto_revision)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, facts.runID, worker, facts.caller, "", d.Severity, note, now.Unix(),
		causeOrUnknown(d.Cause), protocol.DefectPhase(d.Step, d.Severity), d.ChangeID, d.Kind, d.Revision)
	if err != nil {
		return false, err
	}
	s.logf("defect.recorded", "worker", worker, "severity", d.Severity, "change", d.ChangeID, "kind", d.Kind, "note", note)
	return true, nil
}

// autoDefectFromReport is the defect a step report makes, if any. c is the
// change as it stood when the report was accepted: its origin is the author of
// the revision the report is about.
func (s *Store) AutoDefectFromReport(tx *sql.Tx, c protocol.Change, e protocol.Evidence) (bool, error) {
	if e.Result != protocol.StepResultFail || c.Origin.Kind != protocol.OriginWorker || c.Origin.SessionID == "" {
		return false, nil
	}
	d := AutoDefect{ChangeID: c.ID, Revision: e.Revision, Worker: c.Origin.SessionID, Note: e.Note, Step: e.Step}
	switch {
	case e.Step == protocol.StepVerify && e.AfterMerge:
		d.Kind, d.Severity = AutoDefectVerify, AutoDefectVerifySeverity
		d.Cause = protocol.CauseUnknown
		if v, err := strconv.Atoi(e.Fields[protocol.FieldSeverity]); err == nil && protocol.ValidRateSeverity(v) {
			d.Severity = v
		}
	case e.Step == protocol.StepTest && !e.AfterMerge:
		if e.Fields[protocol.FieldFlake] == protocol.FieldYes {
			return false, nil
		}
		d.Kind, d.Severity, d.Cause = AutoDefectTest, AutoDefectTestSeverity, protocol.CauseTestFailure
	default:
		return false, nil
	}
	return s.AddAutoDefect(tx, d)
}

// fixDefectTx records the defect for the worker of shipped change fixed. A
// change that is not merged yet is still being worked on: that is iteration,
// and it records nothing.
func (s *Store) FixDefectTx(tx *sql.Tx, fixed string, severity int) (bool, error) {
	c, ok, err := s.deps.LookupChangeTx(tx, fixed)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, reject("fixes: unknown change %q", fixed)
	}
	if c.State != protocol.ChangeMerged && c.State != protocol.ChangeDone {
		return false, nil
	}
	if severity == 0 {
		severity = AutoDefectFixSeverity
	}
	return s.AddAutoDefect(tx, AutoDefect{ChangeID: c.ID, Kind: AutoDefectFix, Worker: c.Origin.SessionID, Severity: severity,
		Note: "a later change fixes " + c.ID})
}

// RecordFixDefect records the defect of a fix: a new piece of work that says
// it fixes shipped change fixed. It reports whether it recorded one. A change
// that has a defect recorded already, or a hand-filed one for its worker in
// the last hour, gets none.
func (s *Store) RecordFixDefect(fixed string, severity int) (bool, error) {
	if err := protocol.ValidFixes(fixed, severity); err != nil {
		return false, reject("%s", err.Error())
	}
	if fixed == "" {
		return false, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	recorded, err := s.FixDefectTx(tx, fixed, severity)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if recorded {
		if err := s.RefreshPicker(); err != nil {
			return true, fmt.Errorf("refresh quality: %w", err)
		}
	}
	return recorded, nil
}

// refreshAfterAutoDefect refreshes the picker table once a transaction that
// recorded an automatic defect has committed. A failure here is logged: the
// defect is stored, and the next write refreshes again.
func (s *Store) RefreshAfterAutoDefect() {
	if err := s.RefreshPicker(); err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.logf("quality.refresh after an automatic defect: %v", err)
	}
}
