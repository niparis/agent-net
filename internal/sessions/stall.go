package sessions

import (
	"fmt"
	"slices"
	"strconv"
	"time"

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

// SessionWaitsForOthersSQL is true for a session that waits for work it handed
// to others: a worker it started is online, or another session has claimed an
// open step task of a change it submitted. It has no output while it waits, and
// 20 minutes or more of that is normal (decision of 2026-11-12).
const SessionWaitsForOthersSQL = `(EXISTS(SELECT 1 FROM sessions w WHERE w.online=1 AND w.worker<>'' AND json_extract(w.worker,'$.owner')=s.id)
 OR EXISTS(SELECT 1 FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
 WHERE c.caller=s.id AND c.state='open' AND t.claimed_by<>'' AND t.claimed_by<>s.id))`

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
	var stale bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions WHERE ` + StaleStallMarkWhere + `)`).Scan(&stale); err != nil {
		return err
	}
	if !stale {
		sessions, err := StallCandidates(s.db)
		if err != nil {
			return err
		}
		now := s.now()
		if !slices.ContainsFunc(sessions, func(c StallCandidate) bool {
			end, raise := c.due(snap, now, s.parseCheckAnswer)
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
	if _, err := tx.Exec(`UPDATE sessions SET stalled_since=0 WHERE ` + StaleStallMarkWhere); err != nil {
		return err
	}
	sessions, err := StallCandidates(tx)
	if err != nil {
		return err
	}
	now := s.now()
	for _, c := range sessions {
		end, raise := c.due(snap, now, s.parseCheckAnswer)
		if end {
			if _, err := tx.Exec(`UPDATE sessions SET stalled_since=0 WHERE id=?`, c.ID); err != nil {
				return err
			}
		}
		if raise == 0 {
			continue
		}
		sinceText := time.Unix(0, raise).UTC().Format(time.RFC3339)
		s.logf("session.stalled", "session", c.ID, "repo", c.Repo, "harness", c.Harness, "since", sinceText)
		baselineSec := raise / int64(time.Second)
		if _, err := tx.Exec(`UPDATE sessions SET stalled_since=?,stall_asked_for=?,stall_asked_at=? WHERE id=?`,
			baselineSec, baselineSec, now.UnixNano(), c.ID); err != nil {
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

// StaleStallMarkWhere matches a marked session that can no longer stall.
const StaleStallMarkWhere = `stalled_since>0 AND (online=0 OR worker<>'' OR waiting<>'')`

// StallCandidate is a live session as the stall check reads it.
type StallCandidate struct {
	ID, Harness, Status, Worker, Waiting, Repo, Task string
	Online                                           int
	Active, Pending                                  int64
	StalledSince, AskedFor, AskedAt                  int64
	WaitsForOthers                                   bool
}

// StallCandidates reads the live sessions the stall check tests.
func StallCandidates(q Queryer) ([]StallCandidate, error) {
	rows, err := q.Query(`WITH open_pending AS MATERIALIZED (
 SELECT s.id AS recipient,MIN(m.created_at) AS created_at
 FROM sessions s JOIN messages m INDEXED BY messages_waiting
  ON m.recipient=s.id AND m.state IN ('stored','dispatched')
 WHERE s.harness IN ('claude','codex','opencode','pi') AND s.online=1 AND s.worker='' AND s.waiting=''
  GROUP BY s.id
), retry_pending AS MATERIALIZED (
 SELECT m.recipient,MIN(m.created_at) AS created_at
 FROM delivery_retries r JOIN messages m ON m.id=r.message_id
 WHERE m.state='failed' GROUP BY m.recipient
)
 SELECT s.id,s.harness,s.status,s.online,s.worker,s.waiting,
 COALESCE(NULLIF(s.repo_project,''),s.announced_project),s.harness_activity,s.task,
 CASE WHEN op.created_at IS NULL THEN COALESCE(rp.created_at,0)
  WHEN rp.created_at IS NULL THEN op.created_at
  ELSE MIN(op.created_at,rp.created_at) END,
 s.stalled_since,s.stall_asked_for,s.stall_asked_at,
 ` + SessionWaitsForOthersSQL + `
 FROM sessions s
 LEFT JOIN open_pending op ON op.recipient=s.id
 LEFT JOIN retry_pending rp ON rp.recipient=s.id
 WHERE s.harness IN ('claude','codex','opencode','pi') AND s.online=1 AND s.worker='' AND s.waiting=''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StallCandidate
	for rows.Next() {
		var c StallCandidate
		if err := rows.Scan(&c.ID, &c.Harness, &c.Status, &c.Online, &c.Worker, &c.Waiting, &c.Repo, &c.Active, &c.Task, &c.Pending,
			&c.StalledSince, &c.AskedFor, &c.AskedAt, &c.WaitsForOthers); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// due says what the check has to write for one session: end its mark, and
// raise a stall that started at the activity time raise (0 for none).
func (c StallCandidate) due(snap settings.Snapshot, now time.Time, parse func(string) (string, string)) (end bool, raise int64) {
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
