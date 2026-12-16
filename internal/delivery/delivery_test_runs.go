package delivery

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	dbdelivery "github.com/niparis/agent-net/internal/db/delivery"
	"github.com/niparis/agent-net/internal/protocol"
)

// handleTestRun stores one suite that a machine's test-run finished. A run is
// kept only for a session of the sending machine that holds a claim on a test
// nothing and says so in the result.
func (s *Store) RecordTestRun(machine string, rec protocol.TestRun) (protocol.TestRunResult, error) {
	var node string
	err := s.db.QueryRow(`SELECT node_id FROM sessions WHERE id=?`, rec.SessionID).Scan(&node)
	if errors.Is(err, sql.ErrNoRows) || node != machine {
		return protocol.TestRunResult{Note: "not recorded: session is not on this machine"}, nil
	}
	if err != nil {
		return protocol.TestRunResult{}, err
	}
	ctx := context.Background()
	q := dbdelivery.New(s.db)
	claim, err := q.ClaimedTestTask(ctx, dbdelivery.ClaimedTestTaskParams{
		HeadCommit: rec.HeadCommit, Session: rec.SessionID, Step: protocol.StepTest, State: protocol.ChangeOpen,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return protocol.TestRunResult{Note: protocol.TestRunNotClaimed}, nil
	}
	if err != nil {
		return protocol.TestRunResult{}, err
	}
	id := rec.RunID
	if id == "" {
		id = protocol.NewID("tr")
	}
	head := rec.HeadCommit
	if !protocol.ValidCommit(head) {
		head = ""
	}
	now := s.now().Unix()
	started := rec.StartedAt
	if started <= 0 {
		started = now
	}
	exit := rec.ExitCode
	if exit < 0 {
		exit = 1
	}
	err = q.InsertTestRun(ctx, dbdelivery.InsertTestRunParams{
		ID: clip(id, 80), ChangeID: claim.ChangeID, Revision: claim.Revision, Session: rec.SessionID,
		Command: CleanTestRunText(rec.Command, 4096), Cwd: CleanTestRunText(rec.Cwd, 1024), HeadCommit: head,
		ExitCode: int64(exit), DurationMs: max(rec.DurationMS, 0), StartedAt: started, At: now,
	})
	if err != nil {
		return protocol.TestRunResult{}, err
	}
	return protocol.TestRunResult{Recorded: true}, nil
}

// CleanTestRunText makes one bounded line of a recorded command or folder. It
// drops control characters so a record cannot add a line to a task.
func CleanTestRunText(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	return clip(s, limit)
}
