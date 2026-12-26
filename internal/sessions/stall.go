package sessions

import (
	"fmt"
	"slices"
	"strconv"
	"time"

	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	"github.com/niparis/agent-net/internal/settings"
)

// BusyInitialActivity is the activity time a session that reports busy starts
// from, so a session that has just started has no stall baseline.
func BusyInitialActivity(status string, now int64) int64 {
	if status == "busy" {
		return now
	}
	return 0
}

// CheckSessionStalls runs on the gateway's minute tick. A poll of a harness is
// not progress: only output, a turn boundary or a delivery acknowledgement is.
// The mark lives on the session row (decision 0196): no item waits for the
// owner, so the mark may not come from one. It clears on the next activity or
// when the session is no longer eligible, and the log line of a stall is
// raised once for the activity time it started from.
func (s *Store) CheckSessionStalls() error { return s.checkSessionStalls() }

func (s *Store) checkSessionStalls() error {
	if err := s.retireObsoleteNotices(); err != nil {
		return err
	}
	snap, err := s.settingsSnapshot()
	if err != nil {
		return err
	}
	// Most ticks change nothing. The read pool says so without a turn on the
	// writer; a tick with work reads again inside its transaction.
	stale, err := dbsessions.On(s.db).HasStaleStallMark(stmtCtx)
	if err != nil {
		return err
	}
	if !stale {
		sessions, err := dbsessions.StallCandidates(s.db)
		if err != nil {
			return err
		}
		s.overlayStallCandidates(sessions)
		now := s.now()
		if !slices.ContainsFunc(sessions, func(c dbsessions.StallCandidate) bool {
			end, raise := stallDue(c, snap, now, s.parseCheckAnswer)
			return end || raise != 0
		}) {
			return nil
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// A session that cannot stall keeps no mark. Clearing here, with no
	// correlated lookup, keeps the candidate query small: it reads only live
	// sessions and the few rows still marked.
	q := dbsessions.On(tx)
	if err := q.ClearStaleStallMarks(stmtCtx); err != nil {
		return err
	}
	sessions, err := dbsessions.StallCandidates(tx)
	if err != nil {
		return err
	}
	s.overlayStallCandidates(sessions)
	now := s.now()
	for _, c := range sessions {
		end, raise := stallDue(c, snap, now, s.parseCheckAnswer)
		if end {
			if err := q.ClearStallMark(stmtCtx, c.ID); err != nil {
				return err
			}
		}
		if raise == 0 {
			continue
		}
		sinceText := time.Unix(0, raise).UTC().Format(time.RFC3339)
		s.logf("session.stalled", "session", c.ID, "repo", c.Repo, "harness", c.Harness, "since", sinceText)
		baselineSec := raise / int64(time.Second)
		if err := q.MarkStalled(stmtCtx, dbsessions.MarkStalledParams{StalledSince: baselineSec, StallAskedFor: baselineSec,
			StallAskedAt: now.UnixNano(), ID: c.ID}); err != nil {
			return err
		}
		body := fmt.Sprintf("Session %s (%s", s.sessionLabelTx(tx, c.ID), c.Harness)
		if c.Repo != "" {
			body += ", repo " + c.Repo
		}
		body += ") stalled since " + sinceText + "."
		if _, _, err := s.sendToLeadOrCTOTx(tx, c.Repo, c.ID, "stall:"+c.ID+":"+strconv.FormatInt(baselineSec, 10), body); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) overlayStallCandidates(candidates []dbsessions.StallCandidate) {
	if s.deps.PendingHeartbeat == nil {
		return
	}
	for i := range candidates {
		_, _, activity := s.deps.PendingHeartbeat(candidates[i].ID)
		if activity > candidates[i].Active {
			candidates[i].Active = activity
		}
	}
}

// stallDue says what the check has to write for one session: end its mark, and
// raise a stall that started at the activity time raise (0 for none).
func stallDue(c dbsessions.StallCandidate, snap settings.Snapshot, now time.Time, parse func(string) (string, string)) (end bool, raise int64) {
	// An offline session, or one that is not busy and has announced done,
	// has nothing to stall. A busy session that stopped making progress
	// still does, and so does an idle session with a stuck delivery.
	kind, _ := parse(c.Task)
	idleDone := c.Status != "busy" && kind == "done"
	eligible := c.Online != 0 && c.Worker == "" && c.Waiting == "" && !c.WaitsForOthers && !idleDone && (c.Pending > 0 || c.Status == "busy")
	baseline := c.Active
	if c.Status != "busy" && c.Pending > baseline {
		baseline = c.Pending
	}
	baselineSec := baseline / int64(time.Second)
	// The mark is the activity time the stall started from. Newer activity
	// or a session that can no longer stall ends it. An end this sweep made
	// lets a new stall for that newer activity start no wait: it ended when
	// that activity came.
	if c.StalledSince > 0 && (!eligible || baselineSec > c.StalledSince) {
		end = true
		c.StalledSince = 0
	}
	// A stall is not raised again for an activity time it was raised for.
	if !eligible || baseline <= 0 || baselineSec <= c.AskedFor {
		return end, 0
	}
	timeout := snap.Duration("sessions.stall_timeout", settings.Where{Repo: c.Repo})
	if timeout <= 0 || now.Sub(time.Unix(0, baseline)) <= timeout {
		return end, 0
	}
	// One mark at a time, and none within the stall window after the last
	// one ended. Activity that the harness reports late can make a session
	// look stalled again at once, and the marks then came about every hour.
	if c.StalledSince > 0 || (!end && c.AskedAt > 0 && now.Sub(time.Unix(0, c.AskedAt)) < timeout) {
		return end, 0
	}
	return end, baseline
}
