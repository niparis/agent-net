package workers

import (
	"database/sql"
	"encoding/json"
	"errors"

	dbworkers "github.com/niparis/agent-net/internal/db/workers"
	"github.com/niparis/agent-net/internal/protocol"
)

// RecordWorkerAssessment stores an immutable result, idempotently per run. The
// pick rows the result carries, and what the pick read of the quota windows,
// are stored in the same transaction.
// started_at is Unix nanoseconds, the judge's clock when it was asked, so it
// is usually a few seconds before the run's own Unix-second start.
func (s *Store) RecordWorkerAssessment(a protocol.WorkerAssessment) error {
	return s.recordWorkerAssessment(a, false)
}

// RecordWorkerStartAssessment stores the judge result chosen at a start,
// together with the picker's explanation for the model and the pick's rows. The
// machine's daemon sends the same result later; the run id makes that write a
// no-op. The update keeps the note when the machine's write landed first.
func (s *Store) RecordWorkerStartAssessment(a protocol.WorkerAssessment) error {
	return s.recordWorkerAssessment(a, true)
}

// recordWorkerAssessment writes one judge result and its pick rows in one
// transaction. startNote also sets the picker note of an existing row.
func (s *Store) recordWorkerAssessment(a protocol.WorkerAssessment, startNote bool) error {
	reasons, err := json.Marshal(a.Reasons)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	inserted, err := dbworkers.InsertAssessment(tx, a, string(reasons))
	if err != nil {
		return err
	}
	if startNote {
		if err := dbworkers.SetAssessmentNote(tx, a.RunID, a.PickerNote); err != nil {
			return err
		}
	}
	if err := dbworkers.InsertPickRows(tx, a.RunID, a.PickRows); err != nil {
		return err
	}
	if err := insertPickQuota(tx, a.RunID, a.PickRows, a.PickQuota); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// A judge result that arrives after its run (the daemon sends it again when
	// the gateway was unreachable) gives that task its D.
	if inserted && a.D > 0 {
		s.RefreshPickerLogged()
	}
	return nil
}

func (s *Store) WorkerAssessment(session string) (*protocol.WorkerAssessment, error) {
	r, err := dbworkers.LatestAssessment(s.db, session)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a := protocol.WorkerAssessment{RunID: r.RunID, SessionID: r.SessionID, StartedAt: r.StartedAt,
		AssessedAt: r.AssessedAt, Reasoning: int(r.Reasoning), Scope: int(r.Scope), Coupling: int(r.Coupling),
		Uncertainty: int(r.Uncertainty), Verification: int(r.Verification), Risk: int(r.Risk), D: r.D,
		Label: r.Label, Bottleneck: r.Bottleneck, Confidence: r.Confidence, RulesVersion: r.RulesVersion,
		JudgeHarness: r.JudgeHarness, JudgeModel: r.JudgeModel, PickerLabel: r.PickerLabel,
		PickerNote: r.PickerNote, Error: r.Error}
	if err := json.Unmarshal([]byte(r.Reasons), &a.Reasons); err != nil {
		return nil, err
	}
	return &a, nil
}
