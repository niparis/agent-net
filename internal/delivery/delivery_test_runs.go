package delivery

import (
	"database/sql"
	"errors"
	"strings"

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
	var change string
	var revision int
	err = s.db.QueryRow(`SELECT t.change_id,t.revision FROM delivery_step_tasks t
		JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
		WHERE t.claimed_by=? AND t.step=? AND t.after_merge=0 AND c.state=?
		ORDER BY CASE WHEN c.head_commit=? THEN 0 ELSE 1 END, t.created_at DESC, c.seq DESC LIMIT 1`,
		rec.SessionID, protocol.StepTest, protocol.ChangeOpen, rec.HeadCommit).Scan(&change, &revision)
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
	_, err = s.db.Exec(`INSERT OR IGNORE INTO delivery_test_runs
		(id,change_id,revision,session,command,cwd,head_commit,exit_code,duration_ms,started_at,at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		clip(id, 80), change, revision, rec.SessionID,
		CleanTestRunText(rec.Command, 4096), CleanTestRunText(rec.Cwd, 1024), head,
		exit, max(rec.DurationMS, 0), started, now)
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
