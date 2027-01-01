package daemon

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// workerRow is a worker as the daemon database keeps it. A row with an
// ended_reason is a worker that ended. It is kept until the gateway has been
// told (reported) and it is past the longest run time: a hand-back row is also
// what starts its harness session again (resumable).
type workerRow struct {
	RunGeneration                            int
	Evidence                                 *protocol.WorkerEvidence
	ID, Harness, Project, Path, Model, Owner string
	// OwnerName is the caller's display name, for the commit trailers.
	OwnerName                      string
	NativeID, SessionID            string
	PID, PGID                      int
	StartToken                     string
	StartedAt, LastActive, EndedAt time.Time
	EndedReason                    string
	Failure                        string
	// Resumable is true for a worker that ended after a hand-back: a message
	// from its owner starts its harness session again.
	Resumable bool
	// Reported is true when the gateway has been told that the worker ended.
	Reported bool
	// Worktree isolation (W13): the project's main tree, the worktree, its
	// branch, and the commit it started from.
	MainPath, Worktree, Branch, Base string
	// TaskMsg is the last request from the owner; a hand-back answers it.
	TaskMsg string
	// TaskText is the short task line of that request, for status views.
	TaskText string
	// Title is the worker's one-line title, empty when it is derived.
	Title string
	// DoneStatus is the status of the last hand-back, "" if there was none.
	DoneStatus string
	// DonePartial is true when the last hand-back said complete:false.
	DonePartial bool
	// Ref is the harness's own handle for the worker (see worker.ref).
	Ref string
	// TaskFull is the full first task of the worker (at most 64 KiB), so that
	// a new worker can continue it.
	TaskFull string
	// Permissions is the permission level the worker was started with.
	Permissions string
	// Continue and Fix count the owner's messages after a hand-back with
	// complete:no and complete:yes. ContinueRun and FixRun are the part since
	// this run began.
	Continue, Fix       int
	ContinueRun, FixRun int
	// AutoContinue turns the daemon's own continues on or off.
	// AutoContinueCount and AutoContinueRun count those it sent.
	AutoContinue                       bool
	AutoContinueCount, AutoContinueRun int
	// PendingHandback is true after a hand-back until the owner's next message
	// is counted; PendingPartial says whether that hand-back was partial.
	PendingHandback, PendingPartial bool
	// DifficultyAsked and DifficultyUsed are the level the caller asked for
	// and the level the chooser used.
	DifficultyAsked, DifficultyUsed string
	Touches                         string
	TaskID                          string
	MidrunCount, MidrunRun          int
	NoticeSinceRequest, MidrunSeen  bool
	// ChangeID is the delivery change of the worker's work: the one its last
	// complete hand-back recorded, or the one a continue carried over.
	ChangeID string
	// Fixes is the change ID the start named as one it fixes.
	Fixes string
}

// workerColumns is the columns of a full worker row, in the order saveWorker
// writes and scanWorkerRow reads them.
const workerColumns = `id, harness, project, path, model, owner, owner_name, native_id, session_id, pid, pgid,
	start_token, started_at, last_active, ended_at, ended_reason, resumable, reported, main_path, worktree, branch, base,
	task_msg, task_text, title, done_status, done_partial, harness_ref, task_full, permissions,
	continue_count, fix_count, continue_run, fix_run, pending_handback, pending_partial, difficulty_asked, difficulty_used, touches,
	auto_continue, auto_continue_count, auto_continue_run, task_id, midrun_count, midrun_run, notice_since_request, midrun_seen, failure, change_id, fixes, run_generation, run_evidence`

func (s *state) saveWorker(w workerRow) error {
	evidence, err := json.Marshal(w.Evidence)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO workers (`+workerColumns+`)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT (id) DO UPDATE SET run_generation=excluded.run_generation, native_id=excluded.native_id, session_id=excluded.session_id,
		owner_name=excluded.owner_name,
		path=excluded.path, pid=excluded.pid, pgid=excluded.pgid, start_token=excluded.start_token, started_at=excluded.started_at,
		last_active=excluded.last_active, ended_at=excluded.ended_at, ended_reason=excluded.ended_reason, resumable=excluded.resumable,
		reported=excluded.reported, task_msg=excluded.task_msg, task_text=excluded.task_text, title=excluded.title,
		done_status=excluded.done_status, done_partial=excluded.done_partial, harness_ref=excluded.harness_ref,
		task_full=excluded.task_full, permissions=excluded.permissions,
		continue_count=excluded.continue_count, fix_count=excluded.fix_count,
		continue_run=excluded.continue_run, fix_run=excluded.fix_run,
		pending_handback=excluded.pending_handback, pending_partial=excluded.pending_partial,
		difficulty_asked=excluded.difficulty_asked, difficulty_used=excluded.difficulty_used, touches=excluded.touches,
		auto_continue=excluded.auto_continue, auto_continue_count=excluded.auto_continue_count,
		auto_continue_run=excluded.auto_continue_run, task_id=excluded.task_id, midrun_count=excluded.midrun_count,
		midrun_run=excluded.midrun_run, notice_since_request=excluded.notice_since_request, midrun_seen=excluded.midrun_seen, failure=excluded.failure, change_id=excluded.change_id, fixes=excluded.fixes, run_evidence=excluded.run_evidence`,
		w.ID, w.Harness, w.Project, w.Path, w.Model, w.Owner, w.OwnerName, w.NativeID, w.SessionID, w.PID, w.PGID,
		w.StartToken, w.StartedAt.UnixNano(), w.LastActive.UnixNano(), unixNanoOrZero(w.EndedAt), w.EndedReason, boolInt(w.Resumable),
		boolInt(w.Reported), w.MainPath, w.Worktree, w.Branch, w.Base, w.TaskMsg, w.TaskText, w.Title, w.DoneStatus,
		boolInt(w.DonePartial), w.Ref, w.TaskFull, w.Permissions,
		w.Continue, w.Fix, w.ContinueRun, w.FixRun, boolInt(w.PendingHandback), boolInt(w.PendingPartial),
		w.DifficultyAsked, w.DifficultyUsed, w.Touches,
		boolInt(w.AutoContinue), w.AutoContinueCount, w.AutoContinueRun, w.TaskID, w.MidrunCount, w.MidrunRun, boolInt(w.NoticeSinceRequest), boolInt(w.MidrunSeen), w.Failure, w.ChangeID, w.Fixes, w.RunGeneration, string(evidence))
	if err != nil {
		return err
	}
	if w.EndedReason == "" {
		_, err = s.db.Exec(`DELETE FROM cleanup_worktrees WHERE worker_id=?`, w.ID)
	} else if w.MainPath != "" && w.Worktree != "" && w.Branch != "" {
		endedAt := w.EndedAt
		if endedAt.IsZero() {
			endedAt = time.Now()
		}
		_, err = s.db.Exec(`INSERT INTO cleanup_worktrees(worker_id,project,path,branch,ended_at,harness) VALUES(?,?,?,?,?,?) ON CONFLICT(worker_id) DO NOTHING`, w.ID, w.MainPath, w.Worktree, w.Branch, endedAt.UnixNano(), w.Harness)
	}
	return err
}

// touchWorkerActive updates only last_active for a running worker row, so
// periodic activity ticks do not rewrite the full row (including task_full
// and run_evidence) or touch cleanup_worktrees. It returns the number of rows
// updated.
func (s *state) touchWorkerActive(id string, at time.Time) (int64, error) {
	res, err := s.db.Exec(`UPDATE workers SET last_active=? WHERE id=? AND ended_reason='' AND last_active<?`,
		at.UnixNano(), id, at.UnixNano())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// workerExists reports whether the workers table has a row for id.
func (s *state) workerExists(id string) (bool, error) {
	var one int
	err := s.db.QueryRow(`SELECT 1 FROM workers WHERE id=?`, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *state) cleanupWorktrees(project string) ([]cleanupWorktree, error) {
	return querySlice(s.db, `SELECT worker_id,project,path,branch,ended_at,harness,dirty_logged_at FROM cleanup_worktrees WHERE project=?`, func(scan func(...any) error) (cleanupWorktree, error) {
		var w cleanupWorktree
		var ended, dirty int64
		if err := scan(&w.ID, &w.Project, &w.Path, &w.Branch, &ended, &w.Harness, &dirty); err != nil {
			return cleanupWorktree{}, err
		}
		w.EndedAt = time.Unix(0, ended)
		if dirty != 0 {
			w.DirtyLoggedAt = time.Unix(0, dirty)
		}
		return w, nil
	}, project)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func unixNanoOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// workerEndTime returns the best known time when an ended worker last finished.
// Older rows saved before ended_at existed fall back to last_active or started_at.
func workerEndTime(r workerRow) time.Time {
	t := r.EndedAt
	if t.IsZero() {
		t = r.LastActive
	}
	if t.IsZero() || r.StartedAt.After(t) {
		t = r.StartedAt
	}
	return t
}

func (s *state) workers() ([]workerRow, error) {
	return querySlice(s.db, `SELECT `+workerColumns+` FROM workers ORDER BY started_at`, scanWorkerRow)
}

// scanWorkerRow reads one row in workerColumns order.
func scanWorkerRow(scan func(...any) error) (workerRow, error) {
	var w workerRow
	var evidence string
	var started, active, ended int64
	var resumable, reported, partial, pending, pendingPartial, autoContinue, notice, seen int
	if err := scan(&w.ID, &w.Harness, &w.Project, &w.Path, &w.Model, &w.Owner, &w.OwnerName, &w.NativeID, &w.SessionID,
		&w.PID, &w.PGID, &w.StartToken, &started, &active, &ended, &w.EndedReason, &resumable, &reported,
		&w.MainPath, &w.Worktree, &w.Branch, &w.Base, &w.TaskMsg, &w.TaskText, &w.Title, &w.DoneStatus, &partial, &w.Ref, &w.TaskFull, &w.Permissions,
		&w.Continue, &w.Fix, &w.ContinueRun, &w.FixRun, &pending, &pendingPartial, &w.DifficultyAsked, &w.DifficultyUsed, &w.Touches,
		&autoContinue, &w.AutoContinueCount, &w.AutoContinueRun, &w.TaskID, &w.MidrunCount, &w.MidrunRun, &notice, &seen, &w.Failure, &w.ChangeID, &w.Fixes, &w.RunGeneration, &evidence); err != nil {
		return workerRow{}, err
	}
	if err := json.Unmarshal([]byte(evidence), &w.Evidence); err != nil {
		return workerRow{}, err
	}
	w.StartToken = startToken(w.StartToken) // rows saved before startToken may hold padded text
	w.StartedAt, w.LastActive = time.Unix(0, started), time.Unix(0, active)
	if ended > 0 {
		w.EndedAt = time.Unix(0, ended)
	}
	w.Resumable, w.Reported, w.DonePartial = resumable == 1, reported == 1, partial == 1
	w.PendingHandback, w.PendingPartial = pending == 1, pendingPartial == 1
	w.AutoContinue = autoContinue == 1
	w.NoticeSinceRequest = notice == 1
	w.MidrunSeen = seen == 1
	return w, nil
}

// workerBranchesOf returns the branch, worktree and base of each worker that
// owner started in project. Only those columns are read: a branch check needs
// no more.
func (s *state) workerBranchesOf(owner, project string) ([]workerRow, error) {
	return querySlice(s.db, `SELECT branch, worktree, base FROM workers WHERE owner = ? AND project = ?`, func(scan func(...any) error) (workerRow, error) {
		var w workerRow
		return w, scan(&w.Branch, &w.Worktree, &w.Base)
	}, owner, project)
}

// workerBySession returns the worker row of a session, if there is one.
func (s *state) workerBySession(sessionID string) (workerRow, bool, error) {
	w, err := scanWorkerRow(s.db.QueryRow(`SELECT `+workerColumns+` FROM workers WHERE session_id = ?`, sessionID).Scan)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return workerRow{}, false, nil
		}
		return workerRow{}, false, err
	}
	return w, true, nil
}

// workerNativeKnown tells whether a worker record names this harness session,
// whether the worker runs now or ended. The record is kept after a hand-back so
// the owner can start the session again; it also says that the session is a
// worker's, so the plugin of another server may not register it (W19).
func (s *state) workerNativeKnown(harness, native string) bool {
	if native == "" {
		return false
	}
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM workers WHERE harness = ? AND native_id = ?`, harness, native).Scan(&n)
	return n > 0
}

// moveWorkerOwner moves the caller of every worker this daemon holds, so a restart that gave the caller a new session ID does not send
// hand-backs and step tasks to the old one.
func (s *state) moveWorkerOwner(sessionID, newSessionID string) error {
	_, err := s.db.Exec(`UPDATE workers SET owner=? WHERE owner=?`, newSessionID, sessionID)
	return err
}

// setWorkerOwner records owner as the caller of one worker, by its session.
func (s *state) setWorkerOwner(sessionID, owner string) error {
	_, err := s.db.Exec(`UPDATE workers SET owner=? WHERE session_id=?`, owner, sessionID)
	return err
}

// setWorkerChangeID records changeID on the worker's row without rewriting its
// end state.
func (s *state) setWorkerChangeID(id, changeID string) error {
	_, err := s.db.Exec(`UPDATE workers SET change_id=? WHERE id=?`, changeID, id)
	return err
}

func (s *state) deleteWorker(id string) error {
	if err := s.deleteWorkerIdleNotice(id); err != nil {
		return err
	}
	if err := s.deleteWorkerLostNotice(id); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM workers WHERE id = ?`, id)
	return err
}

// markWorkerReported records that the gateway has been told that an ended
// worker ended. It changes nothing when the worker has been started again.
func (s *state) markWorkerReported(id, reason string, generation ...int) error {
	if len(generation) > 0 {
		_, err := s.db.Exec(`UPDATE workers SET reported=1 WHERE id=? AND ended_reason=? AND run_generation=?`, id, reason, generation[0])
		return err
	}
	_, err := s.db.Exec(`UPDATE workers SET reported = 1 WHERE id = ? AND ended_reason = ?`, id, reason)
	return err
}

// Idle notice state survives adoption so a restart does not repeat a notice.
func (s *state) saveWorkerIdleNotice(id string, since time.Time, key, report string, sent bool) error {
	_, err := s.db.Exec(`INSERT INTO worker_idle_notice(worker_id, since, notice_key, report, sent) VALUES(?,?,?,?,?)
 ON CONFLICT(worker_id) DO UPDATE SET since=excluded.since, notice_key=excluded.notice_key, report=excluded.report, sent=excluded.sent`, id, since.UnixNano(), key, report, boolInt(sent))
	return err
}
func (s *state) loadWorkerIdleNotice(id string) (time.Time, string, string, bool, error) {
	var since int64
	var key, report string
	var sent int
	err := s.db.QueryRow(`SELECT since, notice_key, report, sent FROM worker_idle_notice WHERE worker_id=?`, id).Scan(&since, &key, &report, &sent)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, "", "", false, nil
	}
	if err != nil {
		return time.Time{}, "", "", false, err
	}
	return time.Unix(0, since), key, report, sent != 0, nil
}
func (s *state) deleteWorkerIdleNotice(id string) error {
	_, err := s.db.Exec(`DELETE FROM worker_idle_notice WHERE worker_id=?`, id)
	return err
}

// workerLostNotice is what the daemon remembers about the lost notice of one
// run: the notice itself went out, and a later WIP save was reported.
type workerLostNotice struct {
	Sent    bool
	WIPSHA  string
	WIPSent bool
}

// loadWorkerLostNotice returns the state of one run's lost notice. A row from
// another run generation is not about this run.
func (s *state) loadWorkerLostNotice(id string, generation int) (workerLostNotice, error) {
	var st workerLostNotice
	var stored, sent, wipSent int
	err := s.db.QueryRow(`SELECT run_generation, sent, wip_sha, wip_sent FROM worker_lost_notice WHERE worker_id=?`, id).
		Scan(&stored, &sent, &st.WIPSHA, &wipSent)
	if errors.Is(err, sql.ErrNoRows) {
		return workerLostNotice{}, nil
	}
	if err != nil {
		return workerLostNotice{}, err
	}
	if stored != generation {
		return workerLostNotice{}, nil
	}
	st.Sent, st.WIPSent = sent != 0, wipSent != 0
	return st, nil
}

func (s *state) saveWorkerLostNotice(id string, generation int, st workerLostNotice) error {
	_, err := s.db.Exec(`INSERT INTO worker_lost_notice(worker_id, run_generation, sent, wip_sha, wip_sent) VALUES(?,?,?,?,?)
 ON CONFLICT(worker_id) DO UPDATE SET run_generation=excluded.run_generation, sent=excluded.sent,
 wip_sha=excluded.wip_sha, wip_sent=excluded.wip_sent`, id, generation, boolInt(st.Sent), st.WIPSHA, boolInt(st.WIPSent))
	return err
}

func (s *state) deleteWorkerLostNotice(id string) error {
	_, err := s.db.Exec(`DELETE FROM worker_lost_notice WHERE worker_id=?`, id)
	return err
}
