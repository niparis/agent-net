package workers

import (
	"database/sql"
	"encoding/json"
	"errors"

	dbworkers "github.com/niparis/agent-net/internal/db/workers"
	"github.com/niparis/agent-net/internal/protocol"
)

// insertPickQuota stores what a pick read, in the transaction that stores its
// rows. A pick without rows has nothing to explain, and a repeat write of the
// same pick is a no-op.
func insertPickQuota(tx *sql.Tx, runID string, rows []protocol.PickCandidate, q *protocol.PickQuota) error {
	if q == nil || len(rows) == 0 || runID == "" {
		return nil
	}
	raw, err := json.Marshal(q)
	if err != nil {
		return err
	}
	return dbworkers.InsertPickQuota(tx, runID, string(raw))
}

func (s *Store) RecordPickRunEnd(sessionID string, end protocol.PickRunEnd) error {
	runID, err := dbworkers.OpenPickQuotaRunID(s.db, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	usage, err := dbworkers.LatestRunUsage(s.db, sessionID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	end.Tokens = usage
	raw, err := json.Marshal(end)
	if err != nil {
		return err
	}
	return dbworkers.SetPickQuotaRunEnd(s.db, runID, string(raw))
}

// PickQuotaViews reads, for each worker session, what its latest recorded pick
// read and what its run used, in plain words. Sessions without a recorded
// pick are left out. One statement for the read, one for the rows' names.
func (s *Store) PickQuotaViews(sessions []string) (map[string]protocol.PickQuotaView, error) {
	out := map[string]protocol.PickQuotaView{}
	if len(sessions) == 0 {
		return out, nil
	}
	rows, err := dbworkers.PickQuotaViews(s.db, sessions)
	if err != nil {
		return nil, err
	}
	type found struct {
		session, runID string
		read           protocol.PickQuota
		end            *protocol.PickRunEnd
	}
	var picks []found
	seen := map[string]bool{}
	for _, r := range rows {
		if seen[r.SessionID] {
			continue
		}
		seen[r.SessionID] = true
		f := found{session: r.SessionID, runID: r.RunID}
		if err := json.Unmarshal([]byte(r.Read), &f.read); err != nil {
			continue
		}
		if r.RunEnd != "" {
			var e protocol.PickRunEnd
			if json.Unmarshal([]byte(r.RunEnd), &e) == nil {
				f.end = &e
			}
		}
		picks = append(picks, f)
	}
	for _, f := range picks {
		pickRows, err := s.pickRowsForQuota(f.runID)
		if err != nil {
			return nil, err
		}
		read := f.read
		out[f.session] = protocol.PickQuotaView{RunID: f.runID, Lines: protocol.PickQuotaLines(&read, f.end, pickRows), Read: &read, RunEnd: f.end}
	}
	return out, nil
}

// pickRowsForQuota reads the row fields the plain words name: the name, the
// pace room and factor, and the gate's or the ranker's reason, by position.
func (s *Store) pickRowsForQuota(runID string) ([]protocol.PickCandidate, error) {
	rows, err := dbworkers.PickCandidateQuotaRows(s.db, runID)
	if err != nil {
		return nil, err
	}
	var out []protocol.PickCandidate
	for _, row := range rows {
		var r protocol.PickCandidate
		r.Name = row.Name
		r.PaceFactor = row.PaceFactor
		r.SkippedReason = row.SkippedReason
		r.LeftOutReason = row.LeftOutReason
		if row.PaceRoom.Valid {
			v := row.PaceRoom.Float64
			r.PaceRoom = &v
		}
		for len(out) < int(row.Pos) {
			out = append(out, protocol.PickCandidate{})
		}
		out = append(out, r)
	}
	return out, nil
}
