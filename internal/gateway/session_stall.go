package gateway

import (
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/niparis/agent-net/internal/settings"
)

func busyInitialActivity(status string, now int64) int64 {
	if status == "busy" {
		return now
	}
	return 0
}

// announcedDone tells whether the task a session announced reads as the answer
// "done", the same reading the idle check uses.
func announcedDone(task string) bool {
	kind, _ := parseCheckAnswer(task)
	return kind == "done"
}

// sessionWaitsForOthersSQL is true for a session that waits for work it handed
// to others: a worker it started is online, or another session has claimed an
// open step task of a change it submitted. It has no output while it waits, and
// 20 minutes or more of that is normal (decision of 2026-11-12).
const sessionWaitsForOthersSQL = `(EXISTS(SELECT 1 FROM sessions w WHERE w.online=1 AND w.worker<>'' AND json_extract(w.worker,'$.owner')=s.id)
 OR EXISTS(SELECT 1 FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
 WHERE c.caller=s.id AND c.state='open' AND t.claimed_by<>'' AND t.claimed_by<>s.id))`

// checkSessionStalls runs on the gateway's minute tick. A poll of a harness is
// not progress: only output, a turn boundary or a delivery acknowledgement is.
// The mark lives on the session row (decision 0196): no item waits for the
// owner, so the mark may not come from one. It clears on the next activity or
// when the session is no longer eligible, and the log line of a stall is
// raised once for the activity time it started from.
func (s *Store) checkSessionStalls() error {
	if err := s.retireObsoleteNotices(); err != nil {
		return err
	}
	snap, err := s.SettingsSnapshot()
	if err != nil {
		return err
	}
	// Most ticks change nothing. The read pool says so without a turn on the
	// writer; a tick with work reads again inside its transaction.
	var stale bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions WHERE ` + staleStallMarkWhere + `)`).Scan(&stale); err != nil {
		return err
	}
	if !stale {
		sessions, err := stallCandidates(s.db)
		if err != nil {
			return err
		}
		now := s.now()
		if !slices.ContainsFunc(sessions, func(c stallCandidate) bool {
			end, raise := c.due(snap, now)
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
	if _, err := tx.Exec(`UPDATE sessions SET stalled_since=0 WHERE ` + staleStallMarkWhere); err != nil {
		return err
	}
	sessions, err := stallCandidates(tx)
	if err != nil {
		return err
	}
	now := s.now()
	for _, c := range sessions {
		end, raise := c.due(snap, now)
		if end {
			if _, err := tx.Exec(`UPDATE sessions SET stalled_since=0 WHERE id=?`, c.id); err != nil {
				return err
			}
		}
		if raise == 0 {
			continue
		}
		sinceText := time.Unix(0, raise).UTC().Format(time.RFC3339)
		if s.logf != nil {
			s.logf("session.stalled", "session", c.id, "repo", c.repo, "harness", c.harness, "since", sinceText)
		}
		baselineSec := raise / int64(time.Second)
		if _, err := tx.Exec(`UPDATE sessions SET stalled_since=?,stall_asked_for=?,stall_asked_at=? WHERE id=?`,
			baselineSec, baselineSec, now.UnixNano(), c.id); err != nil {
			return err
		}
		body := fmt.Sprintf("Session %s (%s", sessionLabel(tx, c.id), c.harness)
		if c.repo != "" {
			body += ", repo " + c.repo
		}
		body += ") stalled since " + sinceText + "."
		if _, _, err := s.sendToLeadOrChief(tx, c.repo, c.id, "stall:"+c.id+":"+strconv.FormatInt(baselineSec, 10), body); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// staleStallMarkWhere matches a marked session that can no longer stall.
const staleStallMarkWhere = `stalled_since>0 AND (online=0 OR worker<>'' OR waiting<>'')`

// stallCandidate is a live session as the stall check reads it.
type stallCandidate struct {
	id, harness, status, worker, waiting, repo, task string
	online                                           int
	active, pending                                  int64
	stalledSince, askedFor, askedAt                  int64
	waitsForOthers                                   bool
}

func stallCandidates(q interface {
	Query(string, ...any) (*sql.Rows, error)
}) ([]stallCandidate, error) {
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
 ` + sessionWaitsForOthersSQL + `
 FROM sessions s
 LEFT JOIN open_pending op ON op.recipient=s.id
 LEFT JOIN retry_pending rp ON rp.recipient=s.id
 WHERE s.harness IN ('claude','codex','opencode','pi') AND s.online=1 AND s.worker='' AND s.waiting=''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []stallCandidate
	for rows.Next() {
		var c stallCandidate
		if err := rows.Scan(&c.id, &c.harness, &c.status, &c.online, &c.worker, &c.waiting, &c.repo, &c.active, &c.task, &c.pending,
			&c.stalledSince, &c.askedFor, &c.askedAt, &c.waitsForOthers); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// due says what the check has to write for one session: end its mark, and
// raise a stall that started at the activity time raise (0 for none).
func (c stallCandidate) due(snap settings.Snapshot, now time.Time) (end bool, raise int64) {
	// An offline session, or one that is not busy and has announced done,
	// has nothing to stall. A busy session that stopped making progress
	// still does, and so does an idle session with a stuck delivery.
	idleDone := c.status != "busy" && announcedDone(c.task)
	eligible := c.online != 0 && c.worker == "" && c.waiting == "" && !c.waitsForOthers && !idleDone && (c.pending > 0 || c.status == "busy")
	baseline := c.active
	if c.status != "busy" && c.pending > baseline {
		baseline = c.pending
	}
	baselineSec := baseline / int64(time.Second)
	// The mark is the activity time the stall started from. Newer activity
	// or a session that can no longer stall ends it. An end this sweep made
	// lets a new stall for that newer activity start no wait: it ended when
	// that activity came.
	if c.stalledSince > 0 && (!eligible || baselineSec > c.stalledSince) {
		end = true
		c.stalledSince = 0
	}
	// A stall is not raised again for an activity time it was raised for.
	if !eligible || baseline <= 0 || baselineSec <= c.askedFor {
		return end, 0
	}
	timeout := snap.Duration("sessions.stall_timeout", settings.Where{Repo: c.repo})
	if timeout <= 0 || now.Sub(time.Unix(0, baseline)) <= timeout {
		return end, 0
	}
	// One mark at a time, and none within the stall window after the last
	// one ended. Activity that the harness reports late can make a session
	// look stalled again at once, and the marks then came about every hour.
	if c.stalledSince > 0 || (!end && c.askedAt > 0 && now.Sub(time.Unix(0, c.askedAt)) < timeout) {
		return end, 0
	}
	return end, baseline
}
