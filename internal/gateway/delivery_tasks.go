package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// A slash cannot occur in a graph node name, so it cannot be confused with a
// node assignment. The actual delegate nodes are stored separately.
const delegateTaskOwner = "/delegate"
const callerTaskOwner = "/caller"
const mergerTaskOwner = "/merger"

type nodeTaskTarget struct {
	id, owner, session string
	revision           int
	ref                protocol.StepRef
	urgent             bool
	createdAt          int64
	isReminder         bool
	wasNotified        bool // Includes expired notices; a pause must not reclassify these as first notices.
	pullForward        bool
	noticeDue          int64
}

// runHasTest says whether a handed-out run includes the test step before
// merge, whose task carries the test history and machine facts.
func runHasTest(run []protocol.StepRef) bool {
	for _, ref := range run {
		if ref.Step == protocol.StepTest && !ref.AfterMerge {
			return true
		}
	}
	return false
}

func taskDisplayOwner(owner string) string {
	switch owner {
	case callerTaskOwner:
		return "caller"
	case mergerTaskOwner:
		return "merger"
	case delegateTaskOwner:
		return "delegate"
	default:
		return owner
	}
}

func formatAge(d time.Duration) string {
	d = d.Round(time.Second)
	if d <= 0 {
		return "0s"
	}
	if d >= time.Hour {
		h := int(d / time.Hour)
		m := int((d % time.Hour) / time.Minute)
		s := int((d % time.Minute) / time.Second)
		if m == 0 && s == 0 {
			return fmt.Sprintf("%dh", h)
		}
		if s == 0 {
			return fmt.Sprintf("%dh%dm", h, m)
		}
		return fmt.Sprintf("%dh%dm%ds", h, m, s)
	}
	if d >= time.Minute {
		m := int(d / time.Minute)
		s := int((d % time.Minute) / time.Second)
		if s == 0 {
			return fmt.Sprintf("%dm", m)
		}
		return fmt.Sprintf("%dm%ds", m, s)
	}
	return fmt.Sprintf("%ds", int(d/time.Second))
}

// backfillDeliveryTasks makes changes recorded before routing was installed
// eligible for the same durable queue as newly submitted changes. Existing
// task rows retain their captured owners and claims across restarts.
func (s *Store) backfillDeliveryTasks() error {
	rows, err := s.db.Query(`SELECT ` + changeColumns + ` FROM delivery_changes WHERE state IN ('open','merged') ORDER BY seq`)
	if err != nil {
		return err
	}
	var changes []protocol.Change
	for rows.Next() {
		c, err := scanChange(rows)
		if err != nil {
			rows.Close()
			return err
		}
		changes = append(changes, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	pipelines := map[string]protocol.Pipeline{}
	for _, c := range changes {
		p, ok := pipelines[c.Project]
		if !ok {
			p, err = s.deliveryPipeline(c.Project)
			if err != nil {
				return err
			}
			pipelines[c.Project] = p
		}
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		p, err = taskOwners(tx, c, p)
		if err == nil {
			// A task made now for work that finished earlier is ready since
			// the change last moved, so its waiting time is honest.
			readySince := s.now().Unix()
			if c.UpdatedAt > 0 && c.UpdatedAt < readySince {
				readySince = c.UpdatedAt
			}
			err = s.queueSteps(tx, c, p, readySince)
		}
		if err == nil {
			err = retireStepMessages(tx, c.ID)
		}
		if err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

const (
	// noticeLinksSQL lists the notices that open tasks point at: d.key is the
	// session the notice went to, d.value the message.
	noticeLinksSQL = `delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id JOIN json_each(t.notices) d`
	// sessionNoticeSQL is the id of the notice task t sent to session s, or NULL.
	sessionNoticeSQL = `(SELECT value FROM json_each(t.notices) WHERE key=s.id)`
	// liveNoticeSQL holds for a link whose task is open on the current revision,
	// in the phase where it can be reported, and unclaimed or claimed by that
	// session.
	liveNoticeSQL = `t.revision=c.revision AND (t.claimed_by='' OR t.claimed_by=d.key) AND ((t.after_merge=0 AND c.state='open') OR (t.after_merge=1 AND c.state='merged'))`
)

// retireStepMessages removes undelivered notices for obsolete revisions or
// sessions that lost a claim. Already delivered notices remain in the
// conversation; a later claim or report still checks the task.
func retireStepMessages(tx *sql.Tx, change string) error {
	_, err := tx.Exec(`UPDATE messages SET state='expired' WHERE state IN ('stored','dispatched') AND id IN (
		SELECT d.value FROM `+noticeLinksSQL+` WHERE t.change_id=? AND NOT (`+liveNoticeSQL+`))
		AND NOT EXISTS (SELECT 1 FROM `+noticeLinksSQL+` WHERE d.value=messages.id AND `+liveNoticeSQL+`)`, change)
	return err
}

// endStepTasks deletes the open tasks that match where, an expression over the
// table alias t, and expires the undelivered notices that only they pointed
// at. A task that is done keeps no data: its evidence is the record.
func endStepTasks(tx *sql.Tx, where string, args ...any) error {
	if _, err := tx.Exec(`UPDATE messages SET state='expired' WHERE state IN ('stored','dispatched')
		AND id IN (SELECT d.value FROM delivery_step_tasks t, json_each(t.notices) d WHERE `+where+`)
		AND id NOT IN (SELECT d.value FROM delivery_step_tasks t, json_each(t.notices) d WHERE NOT (`+where+`))`, append(args, args...)...); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM delivery_step_tasks AS t WHERE `+where, args...)
	return err
}

// retireObsoleteStepTasks ends step tasks that can no longer be reported:
// every task of a done or stopped change, and a before-merge task once its
// change has merged. State changes retire these themselves; this is the
// safety net for a state written before the tasks existed, for a task that was
// claimed (queueSteps leaves claims alone), and for an old record repaired
// later. The undelivered notices those tasks carried expire with them.
func (s *Store) retireObsoleteStepTasks() error {
	rows, err := s.db.Query(`SELECT c.id,c.state FROM delivery_changes c
		WHERE c.id IN (SELECT change_id FROM delivery_step_tasks)
		AND (c.state IN ('done','stopped') OR (c.state='merged' AND EXISTS (
			SELECT 1 FROM delivery_step_tasks t WHERE t.change_id=c.id AND t.after_merge=0)))`)
	if err != nil {
		return err
	}
	type obsoleteChange struct{ id, state string }
	var changes []obsoleteChange
	for rows.Next() {
		var c obsoleteChange
		if err := rows.Scan(&c.id, &c.state); err != nil {
			rows.Close()
			return err
		}
		changes = append(changes, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	// A stuck notice is a plain message, not linked from a task, so it needs
	// its own retirement even when its task row is already gone.
	var stuck int
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE sender='agent-net'
		AND state IN ('stored','dispatched') AND idem_key LIKE 'delivery:stuck:%')`).Scan(&stuck); err != nil {
		return err
	}
	if len(changes) == 0 && stuck == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, c := range changes {
		if err := endStepTasks(tx, `t.change_id=? AND ((t.after_merge=0 AND ?<>'open') OR (t.after_merge=1 AND ?<>'merged'))`, c.id, c.state, c.state); err != nil {
			return err
		}
		if err := retireStepMessages(tx, c.id); err != nil {
			return err
		}
	}
	if stuck != 0 {
		// The change id follows the prefix "delivery:stuck:", and the last
		// field of the key is the after-merge flag.
		const id = `substr(idem_key,16,instr(substr(idem_key,16),':')-1)`
		if _, err := tx.Exec(`UPDATE messages SET state='expired' WHERE sender='agent-net'
			AND state IN ('stored','dispatched') AND idem_key LIKE 'delivery:stuck:%'
			AND (EXISTS (SELECT 1 FROM delivery_changes c WHERE c.id=` + id + ` AND c.state IN ('done','stopped'))
			 OR (substr(idem_key,-1)='0' AND EXISTS (SELECT 1 FROM delivery_changes c WHERE c.id=` + id + ` AND c.state='merged')))`); err != nil {
			return err
		}
	}
	if _, err := retireUnlinkedStepMessages(tx); err != nil {
		return err
	}
	if _, err := retireEmptyNudgeBatches(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type sqlExecer interface {
	Exec(string, ...any) (sql.Result, error)
}

// retireUnlinkedStepMessages expires a step notice that no task association
// points at any more. Creating a reminder moves the association to the new
// message, so the earlier notice is stale even when its task is still open.
func retireUnlinkedStepMessages(ex sqlExecer) (int64, error) {
	res, err := ex.Exec(`UPDATE messages SET state='expired'
 WHERE sender='agent-net' AND state IN ('stored','dispatched') AND idem_key GLOB 'step_*'
 AND NOT EXISTS (SELECT 1 FROM ` + noticeLinksSQL + ` WHERE d.value=messages.id AND ` + liveNoticeSQL + `)`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// retireEmptyNudgeBatches expires a nudge carrier whose messages have all
// expired. The carrier is the text a session sees, so retiring only the
// originals would still deliver a reminder that no longer applies.
func retireEmptyNudgeBatches(ex sqlExecer) (int64, error) {
	res, err := ex.Exec(`UPDATE messages SET state='expired' WHERE sender='agent-net' AND state IN ('stored','dispatched')
		AND idem_key GLOB 'nudge:*'
		AND NOT EXISTS (SELECT 1 FROM messages o WHERE o.batch_id=messages.id AND o.state<>'expired')`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// closeStepTasks ends every pending step task of c and returns the sessions
// that had claimed one, so each can be told to drop the change. A closed
// change keeps its evidence; only the open tasks end.
func closeStepTasks(tx *sql.Tx, c protocol.Change) ([]string, error) {
	rows, err := tx.Query(`SELECT DISTINCT claimed_by FROM delivery_step_tasks
		WHERE change_id=? AND claimed_by<>'' ORDER BY claimed_by`, c.ID)
	if err != nil {
		return nil, err
	}
	var sessions []string
	for rows.Next() {
		var session string
		if err := rows.Scan(&session); err != nil {
			rows.Close()
			return nil, err
		}
		sessions = append(sessions, session)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if err := endStepTasks(tx, `t.change_id=?`, c.ID); err != nil {
		return nil, err
	}
	return sessions, nil
}

// stepClosedNoticeTx tells a session that had claimed a step that the caller
// closed change c, so it drops the change from its queue instead of reporting.
func (s *Store) stepClosedNoticeTx(tx *sql.Tx, c protocol.Change, session string) (protocol.Message, error) {
	if session == "" || session == c.Caller {
		return protocol.Message{}, nil
	}
	var ok int
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions WHERE id=?)`, session).Scan(&ok); err != nil || ok == 0 {
		return protocol.Message{}, err
	}
	title := protocol.NeutralizeMarkers(c.Title)
	if title == "" {
		title = c.ID
	} else {
		title += " (" + c.ID + ")"
	}
	text := fmt.Sprintf("[agent-net step closed]\nchange: %s\nproject: %s\nrevision: %d\n\n%s was closed by its caller without merge. Drop it from your queue; do not report a step for it.",
		c.ID, protocol.NeutralizeMarkers(c.Project), c.Revision, title)
	now := s.now().UTC()
	m := protocol.Message{ID: protocol.NewID("m"), ConversationID: protocol.NewID("c"), From: "agent-net", FromName: "agent-net", FromHarness: "agent-net",
		To: session, Type: protocol.TypeNotification, Body: text, IdempotencyKey: protocol.NewID("step-closed"),
		CreatedAt: now, ExpiresAt: now.Add(protocol.DefaultTTL), State: protocol.StateStored}
	_, err := tx.Exec(`INSERT INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
		VALUES(?,?,?,?,?,?,?,0,?,?,?,?)`, m.ID, m.ConversationID, m.ParentID, m.From, m.To, m.Type, m.Body,
		m.IdempotencyKey, m.CreatedAt.UnixNano(), m.ExpiresAt.UnixNano(), m.State)
	return m, err
}

func dismissStepInbox(_ *sql.Tx, _ protocol.Change, _ protocol.StepRef, _ int64) error {
	return nil
}

// stepMessageCurrent prevents a task selected for delivery before a claim or
// revision change from being sent afterwards.
func (s *Store) stepMessageCurrent(id string) (bool, error) {
	var current int
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM `+noticeLinksSQL+` JOIN messages m ON m.id=d.value
		WHERE d.value=? AND `+liveNoticeSQL+` AND m.state IN ('stored','dispatched','failed'))`, id).Scan(&current)
	return current != 0, err
}

// stepResultNoticeTx tells the caller when a node-owned step needs attention
// or finishes the change. It is committed together with the evidence.
func (s *Store) stepResultNoticeTx(tx *sql.Tx, c protocol.Change, e protocol.Evidence) (protocol.Message, error) {
	if c.Caller == "" || c.Caller == e.By || c.Caller == e.ReportedBy {
		return protocol.Message{}, nil
	}
	var ok int
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions WHERE id=?)`, c.Caller).Scan(&ok); err != nil || ok == 0 {
		return protocol.Message{}, err
	}
	text := fmt.Sprintf("[agent-net step result]\nchange: %s\nproject: %s\nrevision: %d\ncommit: %s\nstep: %s\nresult: %s\nreported by: %s",
		c.ID, protocol.NeutralizeMarkers(c.Project), c.Revision, e.Commit, e.StepRef.String(), e.Result, protocol.NeutralizeMarkers(e.By))
	if e.Note != "" {
		text += "\nfindings: " + protocol.NeutralizeMarkers(e.Note)
	}
	if len(e.Fields) > 0 {
		fields, err := json.Marshal(e.Fields)
		if err != nil {
			return protocol.Message{}, err
		}
		text += "\nfields: " + protocol.NeutralizeMarkers(string(fields))
	}
	if c.State == protocol.ChangeDone {
		text += "\nThe change has completed its delivery steps."
	} else if c.State == protocol.ChangeStopped {
		text += "\nThe change was closed without merge."
	} else {
		text += "\nReview the result and decide what happens next."
	}
	now := s.now().UTC()
	m := protocol.Message{ID: protocol.NewID("m"), ConversationID: protocol.NewID("c"), From: "agent-net", FromName: "agent-net", FromHarness: "agent-net",
		To: c.Caller, Type: protocol.TypeNotification, Body: text, IdempotencyKey: protocol.NewID("step-result"),
		CreatedAt: now, ExpiresAt: now.Add(protocol.DefaultTTL), State: protocol.StateStored}
	_, err := tx.Exec(`INSERT INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
		VALUES(?,?,?,?,?,?,?,0,?,?,?,?)`, m.ID, m.ConversationID, m.ParentID, m.From, m.To, m.Type, m.Body,
		m.IdempotencyKey, m.CreatedAt.UnixNano(), m.ExpiresAt.UnixNano(), m.State)
	return m, err
}

// taskOwners preserves the owner captured when an unfinished node step became
// ready. A later assignment applies when a different step starts.
func taskOwners(q deliveryQuerier, c protocol.Change, p protocol.Pipeline) (protocol.Pipeline, error) {
	rows, err := q.Query(`SELECT step,for_step,after_merge,owner_node FROM delivery_step_tasks
		WHERE change_id=? AND revision=?`, c.ID, c.Revision)
	if err != nil {
		return protocol.Pipeline{}, err
	}
	defer rows.Close()
	p.Steps = append([]protocol.PipelineStep(nil), p.Steps...)
	for rows.Next() {
		var ref protocol.StepRef
		var owner string
		var after int
		if err := rows.Scan(&ref.Step, &ref.For, &after, &owner); err != nil {
			return protocol.Pipeline{}, err
		}
		ref.AfterMerge = after != 0
		for i := range p.Steps {
			if p.Steps[i].StepRef == ref {
				if ref.Step == protocol.StepApprove && (p.Steps[i].Owner.Kind == protocol.OwnerPerson ||
					(p.Steps[i].Owner.Kind == protocol.OwnerDelegate && owner != delegateTaskOwner)) {
					// A stricter approval rule cannot be bypassed by a task
					// that was queued under the previous rule.
					break
				}
				if owner == callerTaskOwner {
					p.Steps[i].Owner = protocol.StepOwner{Kind: protocol.OwnerCaller}
				} else if owner == mergerTaskOwner {
					p.Steps[i].Owner = protocol.StepOwner{Kind: protocol.OwnerMerger}
				} else if owner == delegateTaskOwner {
					p.Steps[i].Owner = protocol.StepOwner{Kind: protocol.OwnerDelegate}
				} else {
					p.Steps[i].Owner = protocol.StepOwner{Kind: protocol.OwnerNode, Node: owner}
				}
				break
			}
		}
	}
	return p, rows.Err()
}

func checkApprovalTaskPolicy(tx *sql.Tx, c protocol.Change, p protocol.Pipeline, ref protocol.StepRef) error {
	if ref.Step != protocol.StepApprove {
		return nil
	}
	step, ok := p.Find(ref)
	if !ok {
		return reject("approval step is not in the pipeline")
	}
	// Re-read the rule inside the report transaction: settings may have
	// tightened after the pipeline was resolved outside the transaction.
	snap, err := settingsSnapshotTx(tx)
	if err != nil {
		return err
	}
	repo := c.Project
	if _, err := graphKind(tx, repo); err != nil {
		var rejection Rejection
		if !errors.As(err, &rejection) {
			return err
		}
		repo = ""
	}
	key := "delivery.merge_authority"
	if ref.For == protocol.StepDeploy {
		key = "delivery.deploy_rule"
	}
	rule, err := deliveryValue(snap, key, repo)
	if err != nil {
		return err
	}
	written := (ref.For == protocol.StepMerge && rule == protocol.MergeAsk) || (ref.For == protocol.StepDeploy && rule == protocol.DeployOwner)
	delegated := (ref.For == protocol.StepMerge && rule == protocol.MergeDelegated) || (ref.For == protocol.StepDeploy && rule == protocol.DeployAsk)
	if written || step.Owner.Kind == protocol.OwnerPerson {
		return reject("%s requires the owner's written approval", ref)
	}
	if delegated || step.Owner.Kind == protocol.OwnerDelegate {
		var owner string
		err := tx.QueryRow(`SELECT owner_node FROM delivery_step_tasks WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=?`,
			c.ID, c.Revision, ref.Step, ref.For, boolInt(ref.AfterMerge)).Scan(&owner)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if owner != delegateTaskOwner {
			return reject("%s requires a delegate or the owner", ref)
		}
	}
	return nil
}

const defaultStepTaskQuietWindow = 10 * time.Second
const defaultStepTaskRecentWindow = 30 * time.Second
const defaultStepTaskBatchCap = 25

type stepTaskBatch struct {
	session string
	targets []nodeTaskTarget
	timer   *time.Timer
	// timerGen names the quiet-window timer that is armed now. A timer that
	// had already fired when a newer task re-armed it still runs its callback;
	// the callback sees an old generation and does nothing, so a task that
	// just joined the batch waits a full quiet window.
	timerGen uint64
}

func (g *Gateway) quietWindow() time.Duration {
	if g.stepTaskQuietWindow > 0 {
		return g.stepTaskQuietWindow
	}
	if g.opts.StepTaskQuietWindow > 0 {
		return g.opts.StepTaskQuietWindow
	}
	return defaultStepTaskQuietWindow
}

func (g *Gateway) recentWindow() time.Duration {
	if g.stepTaskRecentWindow > 0 {
		return g.stepTaskRecentWindow
	}
	if g.opts.StepTaskRecentWindow > 0 {
		return g.opts.StepTaskRecentWindow
	}
	return defaultStepTaskRecentWindow
}

func (g *Gateway) batchCap() int {
	if g.stepTaskBatchCap > 0 {
		return g.stepTaskBatchCap
	}
	if g.opts.StepTaskBatchCap > 0 {
		return g.opts.StepTaskBatchCap
	}
	return defaultStepTaskBatchCap
}

func (g *Gateway) recordSessionReport(sessionID string) {
	if sessionID == "" {
		return
	}
	g.lastReportMu.Lock()
	if g.lastReportBySession == nil {
		g.lastReportBySession = make(map[string]time.Time)
	}
	g.lastReportBySession[sessionID] = time.Now()
	g.lastReportMu.Unlock()
}

func targetInBatch(list []nodeTaskTarget, t nodeTaskTarget) bool {
	for _, x := range list {
		if x.id == t.id && x.revision == t.revision && x.ref == t.ref && x.session == t.session {
			return true
		}
	}
	return false
}

// sessionHasRecentStepMessage checks if the session has a step-task message created within recentWindow.
func (s *Store) sessionHasRecentStepMessage(session string, recentWindow time.Duration) (bool, error) {
	cutoff := s.now().Add(-recentWindow).UnixNano()
	var exists int
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages m
		WHERE m.recipient=? AND m.sender='agent-net' AND m.idem_key GLOB 'step_*' AND m.state<>'expired'
		AND m.created_at>=?)`, session, cutoff).Scan(&exists)
	return exists != 0, err
}

// stepReminderCutoff returns the oldest message time that still counts as a
// delivered task notice. Zero disables reminders, so any recorded notice
// suppresses a new one.
func (s *Store) stepReminderCutoff() int64 {
	interval := 2 * time.Hour
	if snap, err := s.SettingsSnapshot(); err == nil {
		interval = snap.Duration("delivery.step_reminder", settings.Where{})
	}
	if interval <= 0 {
		return 0
	}
	return s.now().Add(-interval).UnixNano()
}

// verifyReminderAges are measured from the time the step became ready.
var verifyReminderAges = [...]time.Duration{30 * time.Minute, 2 * time.Hour, 8 * time.Hour, 24 * time.Hour}

func verifyReminderDue(ready, last time.Time) time.Time {
	for _, age := range verifyReminderAges {
		if due := ready.Add(age); due.After(last) {
			return due
		}
	}
	age := last.Sub(ready)
	return ready.Add((age/(24*time.Hour) + 1) * 24 * time.Hour)
}

// stepMessageRecorded reports whether the step already has a live task notice
// for this session that is newer than the reminder cutoff.
func (s *Store) stepMessageRecorded(t nodeTaskTarget, cutoff int64) (bool, error) {
	return s.stepMessageRecordedAt(t, cutoff, s.now())
}

func (s *Store) stepMessageRecordedAt(t nodeTaskTarget, cutoff int64, at time.Time) (bool, error) {
	active, _, err := s.stepWaiting(t)
	if err != nil || active {
		return active, err
	}

	if t.ref.AfterMerge && t.ref.Step == protocol.StepVerify && cutoff != 0 {
		var ready, last int64
		var claimed string
		err := s.db.QueryRow(`SELECT created_at,MAX(last_notice_at,last_notice_due_at),claimed_by FROM delivery_step_tasks WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=1`, t.id, t.revision, t.ref.Step, t.ref.For).Scan(&ready, &last, &claimed)
		if err != nil {
			return false, err
		}
		if claimed == "" && last != 0 {
			return at.Before(verifyReminderDue(time.Unix(ready, 0), time.Unix(0, last))), nil
		}
	}
	// Waiting retires undelivered notices. Keep their durable send time so
	// ending the wait cannot bring an ordinary reminder forward or bypass 0s.
	if !t.ref.AfterMerge || t.ref.Step != protocol.StepVerify || cutoff == 0 {
		var last int64
		err := s.db.QueryRow(`SELECT last_notice_at FROM delivery_step_tasks WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=? AND waiting_reason<>''`, t.id, t.revision, t.ref.Step, t.ref.For, boolInt(t.ref.AfterMerge)).Scan(&last)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		if last != 0 && (cutoff == 0 || last >= cutoff) {
			return true, nil
		}
	}
	var recorded int
	err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM delivery_step_tasks t, json_each(t.notices) d JOIN messages m ON m.id=d.value
		WHERE t.change_id=? AND t.revision=? AND t.step=? AND t.for_step=? AND t.after_merge=? AND d.key=?
		AND m.state<>'expired' AND (?=0 OR m.created_at>=?))`,
		t.id, t.revision, t.ref.Step, t.ref.For, boolInt(t.ref.AfterMerge), t.session, cutoff, cutoff).Scan(&recorded)
	return recorded != 0, err
}

func (s *Store) clearTaskUrgent(t nodeTaskTarget) error {
	_, err := s.db.Exec(`UPDATE delivery_step_tasks SET urgent=0 WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=?`,
		t.id, t.revision, t.ref.Step, t.ref.For, boolInt(t.ref.AfterMerge))
	return err
}

// flushStepTasks sends the session's waiting batch now.
func (g *Gateway) flushStepTasks(session string) {
	g.flushStepTasksArmed(session, 0)
}

// flushStepTasksArmed is flushStepTasks for a quiet-window timer. It sends
// the batch only while that timer is the one armed on it (gen 0 sends
// always). A timer that fired just before a new task re-armed the batch is
// stale: sending then would cut the burst in two.
func (g *Gateway) flushStepTasksArmed(session string, gen uint64) {
	g.flushStepTasksArmedContext(context.Background(), session, gen)
}

func (g *Gateway) flushStepTasksArmedContext(ctx context.Context, session string, gen uint64) {
	g.stepBatchesMu.Lock()
	if g.stepBatches == nil {
		g.stepBatchesMu.Unlock()
		return
	}
	b, ok := g.stepBatches[session]
	if ok && gen != 0 && b.timerGen != gen {
		g.stepBatchesMu.Unlock()
		return
	}
	if !ok || len(b.targets) == 0 {
		delete(g.stepBatches, session)
		g.stepBatchesMu.Unlock()
		return
	}
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	toSend := b.targets
	delete(g.stepBatches, session)
	g.stepBatchesMu.Unlock()

	if g.onStepBatchFlushed != nil {
		g.onStepBatchFlushed(session)
	}
	g.sendStepTaskBatch(ctx, toSend)
}

func (g *Gateway) flushStepTaskBatches() {
	g.stepBatchesMu.Lock()
	if g.stepBatches == nil {
		g.stepBatchesMu.Unlock()
		return
	}
	var sessions []string
	for s := range g.stepBatches {
		sessions = append(sessions, s)
	}
	g.stepBatchesMu.Unlock()

	for _, s := range sessions {
		g.flushStepTasks(s)
	}
}

func (g *Gateway) sendStepTaskBatch(ctx context.Context, targets []nodeTaskTarget) {
	if len(targets) == 0 {
		return
	}
	cap := g.batchCap()
	for len(targets) > 0 {
		n := len(targets)
		if n > cap {
			n = cap
		}
		chunk := targets[:n]
		targets = targets[n:]
		m, err := g.store.storeStepTaskMessagesInternal(chunk, true)
		if err != nil {
			g.logLine("error", "where", "step task message", "err", err)
			continue
		}
		if m.ID != "" {
			g.dispatchNudge(ctx, m)
			g.logStepSent(chunk)
		}
	}
}

// logStepSent logs that the gateway sent step work by itself.
func (g *Gateway) logStepSent(targets []nodeTaskTarget) {
	if len(targets) == 0 {
		return
	}
	if len(targets) == 1 {
		g.logLine("delivery.step_dispatched", "change", targets[0].id, "step", targets[0].ref.String())
		return
	}
	g.logLine("delivery.step_dispatched", "count", len(targets))
}

// dispatchStepTasks writes system notifications per eligible session.
// Tasks are coalesced into batches per recipient when the session has recent activity
// or reported the step before it.
func (g *Gateway) dispatchStepTasks(ctx context.Context) {
	g.nudgeMu.Lock()
	defer g.nudgeMu.Unlock()
	batch := &nudgeCollection{}
	if seed, ok := ctx.Value(nudgeSeedKey{}).(protocol.Message); ok {
		batch.messages = append(batch.messages, seed)
	}
	ctx = context.WithValue(ctx, nudgeCollectionKey{}, batch)
	defer g.flushNudges(ctx, batch)

	g.stepDispatchRuns.Add(1)
	defer g.startLoop("dispatchStepTasks")()
	// End tasks the change's state has already made unreportable before
	// choosing what to hand out; their notices must not become reminders.
	if err := g.store.retireObsoleteStepTasks(); err != nil {
		g.logLine("error", "where", "retire obsolete step tasks", "err", err)
	}
	settingsSnap, err := g.store.SettingsSnapshot()
	stuckLimit := 12 * time.Hour
	if err == nil {
		stuckLimit = settingsSnap.Duration("delivery.step_stuck", settings.Where{})
	}
	reminderCutoff := g.store.stepReminderCutoff()

	snap, err := loadCallerSnapshot(g.store.db)
	if err != nil {
		g.logLine("error", "where", "caller snapshot", "err", err)
		return
	}
	g.wakeOfflineStepOwnersWith(ctx, reminderCutoff, snap)
	g.escalateCallerStepsWith(ctx, stuckLimit, snap)
	if err := snap.reloadEscalations(g.store.db); err != nil {
		g.logLine("error", "where", "caller escalations", "err", err)
		return
	}
	g.syncWaitingWorkAsksWith(snap)
	candidateCutoff := reminderCutoff
	if candidateCutoff != 0 {
		candidateCutoff += int64(nudgeLookahead)
	}

	rows, err := g.store.db.Query(`SELECT t.change_id,t.revision,t.step,t.for_step,t.after_merge,t.owner_node,s.id,t.urgent,t.created_at,
		EXISTS(SELECT 1 FROM messages m WHERE m.id=`+sessionNoticeSQL+` AND m.state<>'expired'),
		`+sessionNoticeSQL+` IS NOT NULL
		FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
		JOIN sessions s ON s.online=1 AND s.worker=''
		WHERE `+g.store.stepNotWaitingAt()+` AND t.claimed_by='' AND c.state IN ('open','merged')
		AND ((t.owner_node='/merger' AND `+mergerSessionSQL("s")+`) OR `+sessionRepoSQL+`=t.owner_node OR
		 (t.owner_node=? AND EXISTS(SELECT 1 FROM json_each(t.delegates) a WHERE a.value=`+sessionRepoSQL+` OR a.value='agent:'||COALESCE(s.agent_id,''))))
		AND s.harness NOT IN ('owner','bot','cto')
        AND ((t.step='verify' AND t.after_merge=1 AND ?<>0) OR NOT EXISTS (SELECT 1 FROM messages m
        WHERE m.id=`+sessionNoticeSQL+` AND m.state<>'expired' AND (?=0 OR m.created_at>=?)))`, delegateTaskOwner, candidateCutoff, candidateCutoff, candidateCutoff)
	if err != nil {
		g.logLine("error", "where", "step task targets", "err", err)
		return
	}
	var targets []nodeTaskTarget
	for rows.Next() {
		var target nodeTaskTarget
		var after int
		var urgentInt int
		var isReminderInt int
		if err = rows.Scan(&target.id, &target.revision, &target.ref.Step, &target.ref.For, &after, &target.owner, &target.session, &urgentInt, &target.createdAt, &isReminderInt, &target.wasNotified); err != nil {
			break
		}
		target.ref.AfterMerge = after != 0
		target.urgent = urgentInt != 0
		target.isReminder = isReminderInt != 0
		targets = append(targets, target)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		g.logLine("error", "where", "step task targets", "err", err)
		return
	}

	callerTargets, err := g.store.callerStepTaskTargets(candidateCutoff, snap)
	if err != nil {
		g.logLine("error", "where", "caller step targets", "err", err)
		return
	}
	targets = append(targets, callerTargets...)
	dueSessions, err := g.store.dueNudgeSessionsWith(stuckLimit, snap)
	if err != nil {
		g.logLine("error", "where", "nudge due sessions", "err", err)
		return
	}
	forceFlush := map[string]bool{}
	for session := range dueSessions {
		forceFlush[session] = true
	}
	for _, m := range batch.messages {
		forceFlush[m.To] = true
		dueSessions[m.To] = true
	}
	held := g.store.callerOnlyHold(reminderCutoff)
	candidates := map[string][]nodeTaskTarget{}
	horizon := g.store.now().Add(nudgeLookahead)
	futureCutoff := reminderCutoff
	if futureCutoff != 0 {
		futureCutoff += int64(nudgeLookahead)
	}
	for _, target := range targets {
		if !target.urgent && held.holds(target.id, target.owner, target.createdAt, target.session) {
			continue
		}
		recorded, err := g.store.stepMessageRecorded(target, reminderCutoff)
		if err != nil {
			continue
		}
		if recorded {
			future, err := g.store.stepMessageRecordedAt(target, futureCutoff, horizon)
			if err != nil || future {
				continue
			}
			target.pullForward = true
		} else {
			dueSessions[target.session] = true
			if target.isReminder {
				forceFlush[target.session] = true
			}
		}
		if target.ref.AfterMerge && target.ref.Step == protocol.StepVerify {
			var last int64
			if err := g.store.db.QueryRow(`SELECT MAX(last_notice_at,last_notice_due_at) FROM delivery_step_tasks WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=1`, target.id, target.revision, target.ref.Step, target.ref.For).Scan(&last); err != nil {
				continue
			}
			if last != 0 {
				target.noticeDue = verifyReminderDue(time.Unix(target.createdAt, 0), time.Unix(0, last)).UnixNano()
			}
		}
		candidates[target.session] = append(candidates[target.session], target)
	}
	groups := map[string][]nodeTaskTarget{}
	for session, ts := range candidates {
		if dueSessions[session] {
			groups[session] = ts
		}
	}
	ctx = context.WithValue(ctx, nudgeDueKey{}, dueSessions)
	g.checkStuckStepTasksWith(ctx, stuckLimit, snap)
	reminders, err := g.store.remindPendingBefore(horizon, dueSessions)
	if err != nil {
		g.logLine("error", "where", "pending reminders", "err", err)
	}
	for _, m := range reminders {
		g.dispatchNudge(ctx, m)
	}

	recentBySession := map[string]bool{}
	for session := range groups {
		recent, _ := g.store.sessionHasRecentStepMessage(session, g.recentWindow())
		recentBySession[session] = recent
	}

	cap := g.batchCap()
	quiet := g.quietWindow()

	var urgentTargets []nodeTaskTarget
	var immediateSingle []nodeTaskTarget
	var immediateBatches [][]nodeTaskTarget
	var timerSchedules []string

	g.stepBatchesMu.Lock()
	if g.stepBatches == nil {
		g.stepBatches = make(map[string]*stepTaskBatch)
	}

	for session, group := range groups {
		var batchable []nodeTaskTarget
		for _, t := range group {
			if t.urgent {
				urgentTargets = append(urgentTargets, t)
			} else {
				batchable = append(batchable, t)
			}
		}

		if len(batchable) == 0 {
			continue
		}

		recent := recentBySession[session]
		b, hasBatch := g.stepBatches[session]

		if !recent && (!hasBatch || len(b.targets) == 0) {
			if len(batchable) == 1 {
				immediateSingle = append(immediateSingle, batchable[0])
			} else {
				immediateBatches = append(immediateBatches, batchable)
			}
			continue
		}

		if !hasBatch {
			b = &stepTaskBatch{session: session}
			g.stepBatches[session] = b
		}
		for _, t := range batchable {
			if !targetInBatch(b.targets, t) {
				b.targets = append(b.targets, t)
			}
		}
		for len(b.targets) >= cap {
			chunk := b.targets[:cap]
			b.targets = b.targets[cap:]
			immediateBatches = append(immediateBatches, chunk)
		}
		if len(b.targets) == 0 {
			if b.timer != nil {
				b.timer.Stop()
				b.timer = nil
			}
			delete(g.stepBatches, session)
		} else {
			timerSchedules = append(timerSchedules, session)
		}
	}

	for _, session := range timerSchedules {
		b := g.stepBatches[session]
		if b != nil {
			sess := session
			if b.timer != nil {
				b.timer.Stop()
			}
			g.stepBatchGen++
			gen := g.stepBatchGen
			b.timerGen = gen
			b.timer = time.AfterFunc(quiet, func() {
				g.flushStepTasksArmed(sess, gen)
			})
		}
	}
	g.stepBatchesMu.Unlock()

	for _, t := range urgentTargets {
		m, err := g.store.storeStepTaskMessagesInternal([]nodeTaskTarget{t}, false)
		if err != nil {
			g.logLine("error", "where", "step task message", "err", err)
			continue
		}
		_ = g.store.clearTaskUrgent(t)
		if m.ID != "" {
			g.dispatchNudge(ctx, m)
			g.logStepSent([]nodeTaskTarget{t})
		}
	}
	for _, t := range immediateSingle {
		m, err := g.store.storeStepTaskMessagesInternal([]nodeTaskTarget{t}, false)
		if err != nil {
			g.logLine("error", "where", "step task message", "err", err)
			continue
		}
		if m.ID != "" {
			g.dispatchNudge(ctx, m)
			g.logStepSent([]nodeTaskTarget{t})
		}
	}
	for _, batch := range immediateBatches {
		g.sendStepTaskBatch(ctx, batch)
	}
	for session := range forceFlush {
		// A burst that already has a notice out stays in its quiet window.
		// Flushing it here would cut the same burst into two step-task
		// messages just because an unrelated nudge is due.
		if recentBySession[session] {
			continue
		}
		g.flushStepTasksArmedContext(ctx, session, 0)
	}
}

// checkStuckStepTasks sends a notice to the caller session of any change whose
// ready delivery step has remained unclaimed past the stuck limit.
func (g *Gateway) checkStuckStepTasks(ctx context.Context, stuckLimit time.Duration) {
	snap, err := loadCallerSnapshot(g.store.db)
	if err != nil {
		g.logLine("error", "where", "caller snapshot", "err", err)
		return
	}
	g.checkStuckStepTasksWith(ctx, stuckLimit, snap)
}

func (g *Gateway) checkStuckStepTasksWith(ctx context.Context, stuckLimit time.Duration, snap *callerSnapshot) {
	if stuckLimit <= 0 {
		return
	}
	now := g.store.now()
	cutoff := now.Add(-stuckLimit).Unix()
	dueSessions, _ := ctx.Value(nudgeDueKey{}).(map[string]bool)
	if dueSessions != nil {
		cutoff += int64(nudgeLookahead / time.Second)
	}

	// A merger's step with no holder goes to the top, never back to the merger.
	top, err := topSession(g.store.db)
	if err != nil {
		g.logLine("error", "where", "stuck step top session", "err", err)
		return
	}
	rows, err := g.store.db.Query(`SELECT t.change_id, t.revision, t.step, t.for_step, t.after_merge, t.owner_node, t.created_at, c.caller,c.project,c.title
		FROM delivery_step_tasks t
		JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
		WHERE `+g.store.stepNotWaitingAt()+` AND t.claimed_by='' AND (t.step<>'verify' OR t.after_merge=0 OR t.stuck_notified=0)
		AND ((t.after_merge=0 AND c.state='open') OR (t.after_merge=1 AND c.state='merged'))
		AND c.caller <> ''
		AND t.created_at <= ?
		AND EXISTS (SELECT 1 FROM sessions WHERE id=c.caller)
		AND NOT EXISTS (
			SELECT 1 FROM messages WHERE sender='agent-net' AND idem_key='delivery:stuck:' || t.change_id || ':' || t.revision || ':' || t.step || ':' || t.for_step || ':' || t.after_merge
		)`, cutoff)
	if err != nil {
		g.logLine("error", "where", "stuck step tasks query", "err", err)
		return
	}
	type stuckItem struct {
		changeID        string
		revision        int
		ref             protocol.StepRef
		owner           string
		createdAt       int64
		to              string
		noLead          bool
		changeTitle     string
		caller, project string
	}
	var items []stuckItem
	for rows.Next() {
		var it stuckItem
		var after int
		if err = rows.Scan(&it.changeID, &it.revision, &it.ref.Step, &it.ref.For, &after, &it.owner, &it.createdAt, &it.caller, &it.project, &it.changeTitle); err != nil {
			break
		}
		it.ref.AfterMerge = after != 0
		holder := snap.holder(it.caller, it.ref.Step)
		it.noLead = holder.session == ""
		it.to = snap.liveSession(holder, it.changeID, it.project)
		if it.to == "" {
			it.to = holder.session
		}
		if it.to == "" {
			it.to = top
		}
		items = append(items, it)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		g.logLine("error", "where", "stuck step tasks scan", "err", err)
		return
	}

	for _, it := range items {
		// No chief and no CTO yet: a later pass sends it.
		if it.to == "" {
			continue
		}
		if dueSessions != nil && !dueSessions[it.to] {
			continue
		}
		idemKey := fmt.Sprintf("delivery:stuck:%s:%d:%s:%s:%d", it.changeID, it.revision, it.ref.Step, it.ref.For, boolInt(it.ref.AfterMerge))
		age := now.Sub(time.Unix(it.createdAt, 0))
		ageStr := formatAge(age)
		displayOwner := taskDisplayOwner(it.owner)
		title := protocol.NeutralizeMarkers(it.changeTitle)
		prefix := title + " (" + it.changeID + "): "
		if title == "" {
			prefix = it.changeID + ": "
		}
		body := fmt.Sprintf("%s%s has waited %s for %s; nobody claimed it.",
			prefix, it.ref.String(), ageStr, displayOwner)
		if it.noLead {
			body = fmt.Sprintf("%s%s has waited %s. The merger that started this change has no project lead above it, so nobody can report the step. Name a lead for the project.",
				prefix, it.ref.String(), ageStr)
		}

		m := protocol.Message{
			ID:             protocol.NewID("m"),
			ConversationID: protocol.NewID("c"),
			From:           "agent-net",
			FromName:       "agent-net",
			FromHarness:    "agent-net",
			To:             it.to,
			Type:           protocol.TypeNotification,
			Body:           body,
			IdempotencyKey: idemKey,
			CreatedAt:      now.UTC(),
			ExpiresAt:      now.Add(protocol.DefaultTTL).UTC(),
			State:          protocol.StateStored,
		}

		tx, err := g.store.db.Begin()
		if err != nil {
			g.logLine("error", "where", "stuck step notice begin", "err", err)
			continue
		}
		res, err := tx.Exec(`INSERT OR IGNORE INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
			VALUES(?,?,?,?,?,?,?,0,?,?,?,?)`, m.ID, m.ConversationID, m.ParentID, m.From, m.To, m.Type, m.Body,
			m.IdempotencyKey, m.CreatedAt.UnixNano(), m.ExpiresAt.UnixNano(), m.State)
		if err != nil {
			tx.Rollback()
			g.logLine("error", "where", "stuck step notice insert", "err", err)
			continue
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			tx.Rollback()
			continue
		}
		if _, err := tx.Exec(`UPDATE delivery_step_tasks SET stuck_notified=1 WHERE step='verify' AND after_merge=1 AND change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=?`, it.changeID, it.revision, it.ref.Step, it.ref.For, boolInt(it.ref.AfterMerge)); err != nil {
			tx.Rollback()
			continue
		}
		if err := tx.Commit(); err != nil {
			g.logLine("error", "where", "stuck step notice commit", "err", err)
			continue
		}
		g.store.logMessage(m)
		g.dispatchNudge(ctx, m)
	}
}

// wakeOfflineStepOwners asks only the recorded merger or the change's caller
// to resume. Project and delegate owners can have many old sessions, so their
// tasks wait for an online session. No notice is created until discovery brings
// a session online, preserving batching across its accumulated ready tasks.
func (g *Gateway) wakeOfflineStepOwners(ctx context.Context, reminderCutoff int64) {
	snap, err := loadCallerSnapshot(g.store.db)
	if err != nil {
		g.logLine("error", "where", "caller snapshot", "err", err)
		return
	}
	g.wakeOfflineStepOwnersWith(ctx, reminderCutoff, snap)
}

func (g *Gateway) wakeOfflineStepOwnersWith(ctx context.Context, reminderCutoff int64, snap *callerSnapshot) {
	rows, err := g.store.db.Query(`SELECT t.change_id,t.owner_node,t.created_at,t.urgent,t.step,c.caller,c.project,t.notices
		FROM delivery_step_tasks t CROSS JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
		WHERE `+g.store.stepNotWaitingAt()+` AND t.claimed_by='' AND t.owner_node IN (?,?)
		AND ((t.after_merge=0 AND c.state='open') OR (t.after_merge=1 AND c.state='merged'))`, mergerTaskOwner, callerTaskOwner)
	if err != nil {
		g.logLine("error", "where", "offline step owners", "err", err)
		return
	}
	type wakeTarget struct {
		id                    string
		reminder              bool
		change, owner, notice string
		created               int64
		urgent                int
	}
	var candidates []wakeTarget
	var sessionIDs, noticeIDs []string
	for rows.Next() {
		var t wakeTarget
		var step, caller, project, notices string
		if err = rows.Scan(&t.change, &t.owner, &t.created, &t.urgent, &step, &caller, &project, &notices); err != nil {
			break
		}
		if t.owner == mergerTaskOwner {
			t.id = snap.repos[project].merger
		} else {
			h := snap.holder(caller, step)
			if snap.ownerLive(h, t.change, project) {
				continue
			}
			t.id = h.session
		}
		if t.id == "" {
			continue
		}
		var links map[string]string
		if err = json.Unmarshal([]byte(notices), &links); err != nil {
			break
		}
		t.notice, t.reminder = links[t.id]
		sessionIDs = append(sessionIDs, t.id)
		if t.notice != "" {
			noticeIDs = append(noticeIDs, t.notice)
		}
		candidates = append(candidates, t)
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		g.logLine("error", "where", "offline step owners", "err", err)
		return
	}
	if len(sessionIDs) == 0 {
		return
	}
	args := make([]any, len(sessionIDs))
	for i, id := range sessionIDs {
		args[i] = id
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
	rows, err = g.store.db.Query(`SELECT id FROM sessions WHERE online=0 AND harness IN ('claude','codex','opencode','agy') AND worker='' AND id IN (`+marks+`)`, args...)
	if err != nil {
		g.logLine("error", "where", "offline step owners", "err", err)
		return
	}
	offline := map[string]bool{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			break
		}
		offline[id] = true
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		g.logLine("error", "where", "offline step owners", "err", err)
		return
	}
	messages, err := loadNoticeMessages(g.store.db, noticeIDs)
	if err != nil {
		g.logLine("error", "where", "offline step notices", "err", err)
		return
	}
	held := g.store.callerOnlyHold(reminderCutoff)
	var ids []wakeTarget
	for _, t := range candidates {
		if !offline[t.id] {
			continue
		}
		m, ok := messages[t.notice]
		if ok && m.state != "expired" && (reminderCutoff == 0 || m.createdAt >= reminderCutoff) {
			continue
		}
		if t.urgent == 0 && held.holds(t.change, t.owner, t.created, t.id) {
			continue
		}
		ids = append(ids, t)
	}

	seen := map[string]bool{}
	for _, target := range ids {
		if seen[target.id] {
			continue
		}
		seen[target.id] = true
		a, ok, err := g.store.agentStored(target.id)
		if err != nil {
			g.logLine("error", "where", "offline step owner", "err", err)
			continue
		}
		if ok {
			g.wakeSession(ctx, a)
		}
	}
}

// stepRun returns the steps to hand out in one task: ref, which has just
// become ready, and at most the next step that may follow it in the same task.
// That step must have the same owner, run in the same phase, and wait only for
// ref. Steps left out of this change's pipeline do not break the pairing, but
// the pair never crosses the merge.
func stepRun(p protocol.Pipeline, c protocol.Change, evidence []protocol.Evidence, ref protocol.StepRef) []protocol.StepRef {
	status := p.Status(c, evidence)
	start := -1
	for i := range p.Steps {
		if p.Steps[i].StepRef == ref {
			start = i
			break
		}
	}
	if start < 0 {
		return []protocol.StepRef{ref}
	}
	run := []protocol.StepRef{ref}
	hypothetical := append([]protocol.Evidence(nil), evidence...)
	previous := p.Steps[start]
	for i := start + 1; i < len(p.Steps); i++ {
		next := p.Steps[i]
		if status[i].State == protocol.StepStateSkipped {
			continue
		}
		if next.AfterMerge != p.Steps[start].AfterMerge || next.Owner != previous.Owner || status[i].State != protocol.StepStateWaiting {
			break
		}
		var requires []protocol.Requirement
		for _, r := range next.Requires {
			if r.StepRef == previous.StepRef {
				requires = append(requires, r)
			}
		}
		if len(requires) == 0 {
			break
		}
		hypothetical = append(hypothetical, hypotheticalPass(c, previous, requires))
		if ok, _ := p.Ready(next.StepRef, c, hypothetical); !ok {
			break
		}
		run = append(run, next.StepRef)
		break
	}
	return run
}

// hypotheticalPass is the pass that previous would report, carrying every
// field the next step requires of it. Ready then says whether previous is the
// only thing still missing.
func hypotheticalPass(c protocol.Change, previous protocol.PipelineStep, requires []protocol.Requirement) protocol.Evidence {
	commit := c.HeadCommit
	if previous.AfterMerge {
		commit = c.MergedCommit
	}
	e := protocol.Evidence{ChangeID: c.ID, Revision: c.Revision, StepRef: previous.StepRef,
		Result: protocol.StepResultPass, Commit: commit, Fields: map[string]string{}}
	for _, r := range requires {
		for k, v := range r.Fields {
			if v == protocol.FieldAny {
				v = "set"
			}
			e.Fields[k] = v
		}
	}
	if previous.Independent != "" {
		e.Fields[protocol.FieldIndependent] = previous.Independent
	}
	if len(e.Fields) == 0 {
		e.Fields = nil
	}
	return e
}

func stepRefName(r protocol.StepRef) string {
	name := r.Step
	if r.For != "" {
		name += " for " + r.For
	}
	return name
}

func stepRunNames(run []protocol.StepRef) []string {
	names := make([]string, 0, len(run))
	for _, r := range run {
		names = append(names, stepRefName(r))
	}
	return names
}

// stepReadyNote says when the run's first step became ready. Only that step is
// ready; the rest are the then steps of the same task.
func stepReadyNote(readySince time.Time, run []protocol.StepRef) string {
	note := "ready since " + readySince.UTC().Format(time.RFC3339) + ", not claimed"
	if len(run) > 1 {
		note += ", then " + strings.Join(stepRunNames(run[1:]), ", then ") + " (not ready yet)"
	}
	return note
}

// stepThenNote names a step that still waits on another step of its run.
func stepThenNote(run []protocol.StepRef) string {
	return "then " + strings.Join(stepRunNames(run), ", then ") + " (not ready yet)"
}

// stepTaskDeliverable reports whether a task selected before a batch was
// flushed is still waiting for this session: current revision, unclaimed,
// unfinished, not waiting, and in the phase the task belongs to.
func (s *Store) stepTaskDeliverable(t nodeTaskTarget) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM delivery_step_tasks t
		JOIN delivery_changes c ON c.id=t.change_id
		WHERE t.change_id=? AND t.revision=? AND t.step=? AND t.for_step=? AND t.after_merge=?
		AND t.revision=c.revision AND t.claimed_by='' AND t.owner_node=?
		AND `+s.stepNotWaitingAt()+`
		AND ((t.after_merge=0 AND c.state='open') OR (t.after_merge=1 AND c.state='merged')))`,
		t.id, t.revision, t.ref.Step, t.ref.For, boolInt(t.ref.AfterMerge), t.owner).Scan(&n)
	return n != 0, err
}

func (s *Store) storeStepTaskMessage(t nodeTaskTarget) (protocol.Message, error) {
	return s.storeStepTaskMessages([]nodeTaskTarget{t})
}

func (s *Store) storeStepTaskMessages(targets []nodeTaskTarget) (protocol.Message, error) {
	return s.storeStepTaskMessagesInternal(targets, false)
}

func (s *Store) storeStepTaskMessagesInternal(targets []nodeTaskTarget, forceBatch bool) (protocol.Message, error) {
	type notice struct {
		targets    []nodeTaskTarget
		body, line string
		order      string
		isReminder bool
	}
	type details struct {
		change   protocol.Change
		pipeline protocol.Pipeline
		evidence []protocol.Evidence
	}
	targetID := func(t nodeTaskTarget) string {
		return fmt.Sprintf("%s|%d|%s|%s|%t|%s", t.id, t.revision, t.ref.Step, t.ref.For, t.ref.AfterMerge, t.session)
	}
	loaded := map[string]*details{}
	pipelines := map[string]protocol.Pipeline{}
	stepIndex := func(p protocol.Pipeline, ref protocol.StepRef) int {
		for i := range p.Steps {
			if p.Steps[i].StepRef == ref {
				return i
			}
		}
		return len(p.Steps)
	}
	queue := append([]nodeTaskTarget(nil), targets...)
	for _, t := range queue {
		if _, ok := loaded[t.id]; ok {
			continue
		}
		c, found, err := queryChange(s.db, `id=?`, t.id)
		if err != nil {
			return protocol.Message{}, err
		}
		if !found {
			loaded[t.id] = nil
			continue
		}
		p, ok := pipelines[c.Project]
		if !ok {
			p, err = s.deliveryPipeline(c.Project)
			if err != nil {
				return protocol.Message{}, err
			}
			pipelines[c.Project] = p
		}
		evidence, err := changeEvidence(s.db, c.ID)
		if err != nil {
			return protocol.Message{}, err
		}
		loaded[t.id] = &details{change: c, pipeline: p, evidence: evidence}
	}
	// A dispatch pass can select a task while another pass is flushing the
	// same batch, before that message and its rows are committed. Re-check at
	// write time so a step already recorded is not sent again.
	cutoff := s.stepReminderCutoff()
	kept := queue[:0]
	for _, t := range queue {
		recorded, err := s.stepMessageRecorded(t, cutoff)
		if err != nil {
			return protocol.Message{}, err
		}
		if recorded && t.pullForward {
			futureCutoff := cutoff
			if futureCutoff != 0 {
				futureCutoff += int64(nudgeLookahead)
			}
			recorded, err = s.stepMessageRecordedAt(t, futureCutoff, s.now().Add(nudgeLookahead))
			if err != nil {
				return protocol.Message{}, err
			}
		}
		if recorded {
			continue
		}
		// A claim or a report can land while a batch waits in its quiet window.
		// The task is no longer this session's to hand out then.
		deliverable, err := s.stepTaskDeliverable(t)
		if err != nil {
			return protocol.Message{}, err
		}
		if !deliverable {
			continue
		}
		if !t.isReminder {
			var prior bool
			if err := s.db.QueryRow(`SELECT COALESCE(MAX(m.state<>'expired'),0),COUNT(d.value)>0
                FROM delivery_step_tasks t, json_each(t.notices) d LEFT JOIN messages m ON m.id=d.value
				WHERE t.change_id=? AND t.revision=? AND t.step=? AND t.for_step=? AND t.after_merge=? AND d.key=?`,
				t.id, t.revision, t.ref.Step, t.ref.For, boolInt(t.ref.AfterMerge), t.session).Scan(&prior, &t.wasNotified); err != nil {
				return protocol.Message{}, err
			}
			t.isReminder = prior
		}
		kept = append(kept, t)
	}
	queue = kept
	// Pipeline order keeps a pair together whatever order the dispatch query
	// returned the tasks in.
	sort.SliceStable(queue, func(a, b int) bool {
		ta, tb := queue[a], queue[b]
		if ta.id != tb.id {
			return ta.id < tb.id
		}
		da, db := loaded[ta.id], loaded[tb.id]
		if da == nil || db == nil {
			return false
		}
		return stepIndex(da.pipeline, ta.ref) < stepIndex(db.pipeline, tb.ref)
	})
	var notices []notice
	seen := map[string]bool{}
	isBatch := forceBatch || len(targets) > 1
	for i, t := range queue {
		if seen[targetID(t)] {
			continue
		}
		seen[targetID(t)] = true
		d := loaded[t.id]
		if d == nil {
			continue
		}
		c := d.change
		if c.Revision != t.revision || (t.ref.AfterMerge && c.State != protocol.ChangeMerged) || (!t.ref.AfterMerge && c.State != protocol.ChangeOpen) {
			continue
		}
		// A task whose pair partner was claimed or reported before the batch
		// flushed is only the next step of a run. It is not ready on its own,
		// so a reminder must not announce it as ready.
		firstReady, _ := d.pipeline.Ready(t.ref, c, d.evidence)
		if t.createdAt == 0 {
			_ = s.db.QueryRow(`SELECT created_at FROM delivery_step_tasks WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=?`,
				t.id, t.revision, t.ref.Step, t.ref.For, boolInt(t.ref.AfterMerge)).Scan(&t.createdAt)
		}
		commit := c.HeadCommit
		if t.ref.AfterMerge {
			commit = c.MergedCommit
		}
		// Hand out the next step after this one in the same task when it waits
		// only for this step and the same session owns it.
		group := []nodeTaskTarget{t}
		run := []protocol.StepRef{t.ref}
		for _, ref := range stepRun(d.pipeline, c, d.evidence, t.ref)[1:] {
			paired := -1
			for j := i + 1; j < len(queue); j++ {
				candidate := queue[j]
				if seen[targetID(candidate)] || candidate.id != t.id || candidate.revision != t.revision ||
					candidate.session != t.session || candidate.ref != ref {
					continue
				}
				paired = j
				break
			}
			if paired < 0 {
				break
			}
			seen[targetID(queue[paired])] = true
			group = append(group, queue[paired])
			run = append(run, ref)
		}
		displayOwner := taskDisplayOwner(t.owner)
		readyNote := stepReadyNote(time.Unix(t.createdAt, 0), run)
		if !firstReady {
			readyNote = stepThenNote(run)
		}
		if len(group) == 1 {
			// A reminder for a step that still waits on another step has
			// nothing to act on. Keep handing it out as a first notice only.
			if t.isReminder && !firstReady {
				continue
			}
			line := fmt.Sprintf("change: %s | step: %s | after_merge: %t | commit: %s | title: %s", c.ID, t.ref.String(), t.ref.AfterMerge, commit, protocol.NeutralizeMarkers(c.Title))
			if t.isReminder {
				line += " | " + readyNote
			}
			var body string
			if !isBatch {
				encoded, err := json.Marshal(d.evidence)
				if err != nil {
					return protocol.Message{}, err
				}
				var stat string
				err = s.db.QueryRow(`SELECT diff_stat FROM delivery_revisions WHERE change_id=? AND number=?`, c.ID, t.revision).Scan(&stat)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return protocol.Message{}, err
				}
				if stat == "" {
					stat = "not available"
				}
				signalText := c.Origin.Visual().Lines()
				if signalText != "" {
					stat += "\n" + signalText
				}
				if runHasTest([]protocol.StepRef{t.ref}) {
					if facts := s.testStepFacts(c, d.evidence, t.session); facts != "" {
						stat += "\n" + facts
					}
				}
				header := "[agent-net step task]"
				reminderNote := ""
				if t.isReminder {
					header = "[agent-net step task reminder]"
					reminderNote = "\n" + readyNote
				}
				body = fmt.Sprintf("%s%s\nchange: %s\nproject: %s\nbranch: %s\nrevision: %d\ncommit: %s\nuncommitted: %t\nstep: %s\nowner: %s\ntitle: %s\ndiff stat:\n%s\nevidence: %s\nreport fields: %s",
					header, reminderNote, c.ID, protocol.NeutralizeMarkers(c.Project), protocol.NeutralizeMarkers(c.Branch), c.Revision, commit, c.Uncommitted, t.ref.String()+"\n"+s.stepContract(c.Project, t.ref.Step), protocol.NeutralizeMarkers(displayOwner),
					protocol.NeutralizeMarkers(c.Title), protocol.NeutralizeMarkers(stat), protocol.NeutralizeMarkers(string(encoded)), strings.Join(d.pipeline.ReportFields(t.ref), ", "))
				if doneText := changeDoneText(c, []protocol.StepRef{t.ref}); doneText != "" {
					body += "\n" + doneText
				}
				body += "\nClaim the task with agent_step_claim before starting, then report the result with agent_step_report from your session."
			}
			waitNote := s.wasWaiting(group)
			body += waitNote
			line += waitNote
			if doneLine := changeDoneLine(c, []protocol.StepRef{t.ref}); doneLine != "" {
				line += doneLine
			}
			if !isBatch {
				body += "\n" + protocol.FrictionReportLine
			}
			line += "\n" + s.stepContract(c.Project, t.ref.Step) + "\n" + protocol.FrictionReportLine
			notices = append(notices, notice{targets: group, body: body, line: line, isReminder: t.isReminder})
			continue
		}
		isReminder, allReminder := false, true
		for _, gt := range group {
			if gt.isReminder {
				isReminder = true
			} else {
				allReminder = false
			}
		}
		// A group of reminders that starts with a step still waiting on another
		// step has nothing to act on. A first notice in the group keeps today's
		// hand-out behaviour.
		if allReminder && !firstReady {
			continue
		}
		names := stepRunNames(run)
		steps := strings.Join(names, ", ")
		if t.ref.AfterMerge {
			steps += " (after merge)"
		}
		encoded, err := json.Marshal(d.evidence)
		if err != nil {
			return protocol.Message{}, err
		}
		var stat string
		err = s.db.QueryRow(`SELECT diff_stat FROM delivery_revisions WHERE change_id=? AND number=?`, c.ID, t.revision).Scan(&stat)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return protocol.Message{}, err
		}
		if stat == "" {
			stat = "not available"
		}
		signalText := c.Origin.Visual().Lines()
		if signalText != "" {
			stat += "\n" + signalText
		}
		if runHasTest(run) {
			if facts := s.testStepFacts(c, d.evidence, t.session); facts != "" {
				stat += "\n" + facts
			}
		}
		var fields []string
		for _, ref := range run {
			want := d.pipeline.ReportFields(ref)
			text := "(none)"
			if len(want) > 0 {
				text = strings.Join(want, ", ")
			}
			fields = append(fields, stepRefName(ref)+": "+text)
		}
		order := strings.Join(names, ", then ")
		line := fmt.Sprintf("change: %s | steps: %s | after_merge: %t | commit: %s | title: %s", c.ID, steps, t.ref.AfterMerge, commit, protocol.NeutralizeMarkers(c.Title))
		if isReminder {
			line += " | " + readyNote
		}
		header := "[agent-net step tasks]"
		reminderNote := ""
		if isReminder {
			header = "[agent-net step task reminder]"
			reminderNote = "\n" + readyNote
		}
		body := fmt.Sprintf("%s%s\nchange: %s\nproject: %s\nbranch: %s\nrevision: %d\ncommit: %s\nuncommitted: %t\nsteps: %s\nowner: %s\ntitle: %s\ndiff stat:\n%s\nevidence: %s\nreport fields:\n%s",
			header, reminderNote, c.ID, protocol.NeutralizeMarkers(c.Project), protocol.NeutralizeMarkers(c.Branch), c.Revision, commit, c.Uncommitted, steps+"\n"+s.stepContracts(c.Project, run), protocol.NeutralizeMarkers(displayOwner),
			protocol.NeutralizeMarkers(c.Title), protocol.NeutralizeMarkers(stat), protocol.NeutralizeMarkers(string(encoded)), strings.Join(fields, "\n"))
		if doneText := changeDoneText(c, run); doneText != "" {
			body += "\n" + doneText
		}
		body += "\nClaim and report each step in order: " + order + "."
		waitNote := s.wasWaiting(group)
		body += waitNote
		line += waitNote
		if doneLine := changeDoneLine(c, run); doneLine != "" {
			line += doneLine
		}
		body += "\n" + protocol.FrictionReportLine
		line += "\n" + s.stepContracts(c.Project, run) + "\n" + protocol.FrictionReportLine
		notices = append(notices, notice{targets: group, body: body, line: line, order: order, isReminder: isReminder})
	}
	if len(notices) == 0 {
		return protocol.Message{}, nil
	}
	t := notices[0].targets[0]
	now := s.now().UTC()
	m := protocol.Message{ID: protocol.NewID("m"), ConversationID: protocol.NewID("c"), From: "agent-net", FromName: "agent-net", FromHarness: "agent-net",
		To: t.session, Type: protocol.TypeNotification, IdempotencyKey: protocol.NewID("step"),
		CreatedAt: now, ExpiresAt: now.Add(protocol.DefaultTTL), State: protocol.StateStored}
	tx, err := s.db.Begin()
	if err != nil {
		return protocol.Message{}, err
	}
	defer tx.Rollback()
	var included []notice
	for _, item := range notices {
		added := false
		for _, t := range item.targets {
			// A notice can expire while its task remains unclaimed: the new notice
			// takes the session's place in the map.
			res, err := tx.Exec(`UPDATE delivery_step_tasks SET notices=json_patch(notices,json_object(?,?)),
			last_notice_at=?,last_notice_due_at=MAX(last_notice_due_at,?)
			WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=? AND claimed_by='' AND owner_node=?
			AND EXISTS(SELECT 1 FROM delivery_changes c WHERE c.id=delivery_step_tasks.change_id AND c.revision=delivery_step_tasks.revision
			AND ((delivery_step_tasks.after_merge=0 AND c.state='open') OR (delivery_step_tasks.after_merge=1 AND c.state='merged')))`,
				t.session, m.ID, s.now().UnixNano(), t.noticeDue, t.id, t.revision, t.ref.Step, t.ref.For, boolInt(t.ref.AfterMerge), t.owner)
			if err != nil {
				return protocol.Message{}, err
			}
			if n, err := res.RowsAffected(); err != nil {
				return protocol.Message{}, err
			} else if n > 0 {
				added = true
			}
		}
		if added {
			included = append(included, item)
		}
	}
	if len(included) == 0 {
		return protocol.Message{}, nil
	}
	if len(included) == 1 && included[0].body != "" {
		m.Body = included[0].body
	} else {
		hasReminder := false
		for _, item := range included {
			if item.isReminder {
				hasReminder = true
				break
			}
		}
		header := "[agent-net step tasks]"
		if hasReminder {
			header = "[agent-net step task reminders]"
		}
		lines := []string{header}
		for _, item := range included {
			lines = append(lines, item.line)
		}
		for _, item := range included {
			if item.order == "" {
				continue
			}
			prefix := ""
			if len(included) > 1 {
				prefix = "Change " + item.targets[0].id + ": "
			}
			lines = append(lines, prefix+"Claim and report each step in order: "+item.order+".")
		}
		lines = append(lines, "Claim each task with agent_step_claim before starting, then report the result with agent_step_report from your session. Use agent_changes_find for change details.")
		m.Body = strings.Join(lines, "\n")
	}
	if _, err = tx.Exec(`INSERT INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
		VALUES(?,?,?,?,?,?,?,0,?,?,?,?)`, m.ID, m.ConversationID, m.ParentID, m.From, m.To, m.Type, m.Body,
		m.IdempotencyKey, m.CreatedAt.UnixNano(), m.ExpiresAt.UnixNano(), m.State); err != nil {
		return protocol.Message{}, err
	}
	if err = tx.Commit(); err != nil {
		return protocol.Message{}, err
	}
	s.logMessage(m)
	return m, nil
}

// queueSteps is called in the same transaction as a submit or report.
func (s *Store) queueSteps(tx *sql.Tx, c protocol.Change, p protocol.Pipeline, now int64) error {
	evidence, err := changeEvidence(tx, c.ID)
	if err != nil {
		return err
	}
	// A step whose phase has ended can no longer be reported: a before-merge
	// step once the change merged, and any step once it is done or stopped.
	// End it even when it was claimed, so no reminder or notice outlives the
	// phase it belonged to.
	if err := endStepTasks(tx, `t.change_id=? AND t.revision=? AND ((t.after_merge=0 AND ?<>'open') OR (t.after_merge=1 AND ?<>'merged'))`,
		c.ID, c.Revision, c.State, c.State); err != nil {
		return err
	}
	if c.State == protocol.ChangeDone || c.State == protocol.ChangeStopped {
		if _, err := tx.Exec(`DELETE FROM gateway_state WHERE key GLOB ?`, stepNodePrefix+c.ID+"/*"); err != nil {
			return err
		}
	}
	for _, step := range p.Steps {
		if step.Step == protocol.StepApprove && step.Owner.Kind == protocol.OwnerNone {
			if err := dismissStepInbox(tx, c, step.StepRef, s.now().UnixNano()); err != nil {
				return err
			}
		}
	}
	// Retire unclaimed work outside the ready steps and their paired partners. Claims stay
	// with their current owner; retired tasks can be queued again when ready.
	ready := p.NextSteps(c, evidence)
	args := []any{c.ID, c.Revision}
	where := `t.change_id=? AND t.revision=? AND t.claimed_by=''`
	keep := append([]protocol.StepRef(nil), ready...)
	for _, ref := range ready {
		keep = append(keep, stepRun(p, c, evidence, ref)[1:]...)
	}
	for _, ref := range keep {
		where += ` AND NOT (t.step=? AND t.for_step=? AND t.after_merge=?)`
		args = append(args, ref.Step, ref.For, boolInt(ref.AfterMerge))
	}
	if err := endStepTasks(tx, where, args...); err != nil {
		return err
	}
	for _, ref := range p.NextSteps(c, evidence) {
		step, ok := p.Find(ref)
		if !ok {
			continue
		}
		if step.Owner.Kind == protocol.OwnerPerson || (step.Owner.Kind == protocol.OwnerDelegate && ref.Step == protocol.StepApprove) {
			if step.Owner.Kind == protocol.OwnerPerson {
				if err := endStepTasks(tx, `t.change_id=? AND t.revision=? AND t.step=? AND t.for_step=? AND t.after_merge=?`,
					c.ID, c.Revision, ref.Step, ref.For, boolInt(ref.AfterMerge)); err != nil {
					return err
				}
			}
			if err := s.queueOwnerApproval(tx, c, ref); err != nil {
				return err
			}
			if step.Owner.Kind == protocol.OwnerDelegate {
				if err := s.queueDelegateTask(tx, c, ref, now); err != nil {
					return err
				}
			}
			continue
		}
		ownerNode, ok := stepTaskOwner(step)
		if !ok {
			continue
		}
		if ref.Step == protocol.StepApprove {
			if err := dismissStepInbox(tx, c, ref, s.now().UnixNano()); err != nil {
				return err
			}
		} else if slices.ContainsFunc(evidence, func(e protocol.Evidence) bool { return e.Revision == c.Revision && e.StepRef == ref }) {
			// A reported step whose pass did not count (not independent
			// enough) gets no new task: its reporter may report again.
			continue
		}
		result, err := tx.Exec(`INSERT OR IGNORE INTO delivery_step_tasks
			(change_id,revision,step,for_step,after_merge,owner_node,created_at) VALUES(?,?,?,?,?,?,?)`,
			c.ID, c.Revision, ref.Step, ref.For, boolInt(ref.AfterMerge), ownerNode, now)
		if err != nil {
			return err
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if inserted == 0 {
			// The step was already handed out; a later step that becomes ready
			// now is its own task, not another partner for an old notice.
			continue
		}
		// Hand the next step out with this one when it needs only this step.
		// Each step keeps its own task row, evidence and order.
		for _, next := range stepRun(p, c, evidence, ref)[1:] {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO delivery_step_tasks
				(change_id,revision,step,for_step,after_merge,owner_node,created_at) VALUES(?,?,?,?,?,?,?)`,
				c.ID, c.Revision, next.Step, next.For, boolInt(next.AfterMerge), ownerNode, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// stepTaskOwner is the owner a task of step keeps: the caller, the merger or a
// node. Other owners have no plain task.
func stepTaskOwner(step protocol.PipelineStep) (string, bool) {
	switch step.Owner.Kind {
	case protocol.OwnerCaller:
		return callerTaskOwner, true
	case protocol.OwnerMerger:
		return mergerTaskOwner, true
	case protocol.OwnerNode:
		return step.Owner.Node, true
	}
	return "", false
}

// reopenStepTask queues the task of a step again after it was reported, held
// by claimedBy. It does nothing while the step has an open task.
func reopenStepTask(tx *sql.Tx, c protocol.Change, p protocol.Pipeline, ref protocol.StepRef, claimedBy string, now int64) error {
	step, ok := p.Find(ref)
	if !ok {
		return nil
	}
	owner, ok := stepTaskOwner(step)
	if !ok {
		return nil
	}
	_, err := tx.Exec(`INSERT OR IGNORE INTO delivery_step_tasks(change_id,revision,step,for_step,after_merge,owner_node,claimed_by,created_at) VALUES(?,?,?,?,?,?,?,?)`,
		c.ID, c.Revision, ref.Step, ref.For, boolInt(ref.AfterMerge), owner, claimedBy, now)
	return err
}

// missingTaskError says why a step has no open task: its evidence names who
// reported it, or it never reached its owner.
func missingTaskError(tx *sql.Tx, c protocol.Change, ref protocol.StepRef, otherwise string) error {
	var by string
	err := tx.QueryRow(`SELECT COALESCE(NULLIF(reported_by,''),by_session) FROM delivery_evidence
		WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=? ORDER BY seq DESC LIMIT 1`,
		c.ID, c.Revision, ref.Step, ref.For, boolInt(ref.AfterMerge)).Scan(&by)
	if err == nil {
		return reject("%s was already reported by %s", ref, by)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return reject(otherwise, ref)
}

func (s *Store) queueDelegateTask(tx *sql.Tx, c protocol.Change, ref protocol.StepRef, now int64) error {
	// A previously queued node approval is no longer sufficient for a
	// delegated rule. Retire its notices before replacing it with delegates.
	var previous string
	err := tx.QueryRow(`SELECT owner_node FROM delivery_step_tasks WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=?`,
		c.ID, c.Revision, ref.Step, ref.For, boolInt(ref.AfterMerge)).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if previous != "" && previous != delegateTaskOwner {
		if err := endStepTasks(tx, `t.change_id=? AND t.revision=? AND t.step=? AND t.for_step=? AND t.after_merge=?`,
			c.ID, c.Revision, ref.Step, ref.For, boolInt(ref.AfterMerge)); err != nil {
			return err
		}
	}
	delegates, err := delegateAgents(tx, c)
	if err != nil {
		return err
	}
	encoded, _ := json.Marshal(delegates)
	_, err = tx.Exec(`INSERT OR IGNORE INTO delivery_step_tasks(change_id,revision,step,for_step,after_merge,owner_node,created_at,delegates)
		VALUES(?,?,?,?,?,?,?,?)`, c.ID, c.Revision, ref.Step, ref.For, boolInt(ref.AfterMerge), delegateTaskOwner, now, string(encoded))
	return err
}

// delegateAgents lists the agents above the change's repo in the tree: the
// repo lead, written as "agent:<id>". The caller is never its own approver
// (decision 0089).
func delegateAgents(tx *sql.Tx, c protocol.Change) ([]string, error) {
	var caller string
	if err := tx.QueryRow(`SELECT COALESCE(agent_id,'') FROM sessions WHERE id=?`, c.Caller).Scan(&caller); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var out []string
	add := func(agent string) {
		if agent == "" || agent == caller {
			return
		}
		for _, have := range out {
			if have == "agent:"+agent {
				return
			}
		}
		out = append(out, "agent:"+agent)
	}
	lead, err := repoTopAgentQ(tx, c.Project)
	if err != nil {
		return nil, err
	}
	add(lead)
	return out, nil
}

func (s *Store) queueOwnerApproval(tx *sql.Tx, c protocol.Change, ref protocol.StepRef) error {
	commit := c.HeadCommit
	if ref.AfterMerge {
		commit = c.MergedCommit
	}
	about := "step:" + stepAboutID(c.ID, c.Revision, ref, commit)
	// Every gateway start queues the open steps again. The about ID names the
	// step, revision and commit, so an ask stored for it stands, whichever
	// caller session sent it and however that release worded it.
	var asked bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE idem_key GLOB 'owner_item:step:*' AND idem_key>=? AND idem_key<?)`,
		ownerItemKeyPrefix+about+":", ownerItemKeyPrefix+about+";").Scan(&asked); err != nil || asked {
		return err
	}
	args := map[string]any{
		"change": c.ID, "step": ref.Step, "commit": commit,
		"result": protocol.StepResultPass, "owner_words": "<quote the owner's words>",
	}
	if ref.For != "" {
		args["for"] = ref.For
	}
	if ref.AfterMerge {
		args["after_merge"] = true
	}
	// An approval is recorded by any session that has the owner's words. Only
	// the CTO's operation completes another @owner step.
	how := "The CTO completes it on the owner's words with " + ctoOpCallText(protocol.OpDeliveryOwnerAnswer, args)
	if ref.Step == protocol.StepApprove {
		how = "When the owner has typed the approval, in any session, record it with agent_step_report " + callArgsText(args)
	}
	body := fmt.Sprintf("Approve %s for change %s, project %s, branch %s, commit %s\n%s",
		strings.TrimPrefix(ref.String(), "approve for "), c.ID, c.Project, c.Branch, commit, how)
	_, _, err := s.sendToChief(tx, c.Caller, about, body)
	return err
}

// changeDoneText is the done list the accept and review step tasks repeat, so
// the reviewer grades the same outcomes the brief named. Other steps get none.
func changeDoneText(c protocol.Change, refs []protocol.StepRef) string {
	if len(c.Done) == 0 || !stepChecksDone(refs) {
		return ""
	}
	var b strings.Builder
	b.WriteString("definition of done (check each):")
	wrote := false
	for _, item := range c.Done {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		b.WriteString("\n- " + protocol.NeutralizeMarkers(item))
		wrote = true
	}
	if !wrote {
		return ""
	}
	return b.String()
}

// changeDoneLine is changeDoneText as one line, for a batch notice.
func changeDoneLine(c protocol.Change, refs []protocol.StepRef) string {
	if len(c.Done) == 0 || !stepChecksDone(refs) {
		return ""
	}
	var items []string
	for _, item := range c.Done {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, protocol.NeutralizeMarkers(item))
		}
	}
	if len(items) == 0 {
		return ""
	}
	return " | check each: " + strings.Join(items, "; ")
}

// stepChecksDone tells whether one of these steps is an accept or a review.
func stepChecksDone(refs []protocol.StepRef) bool {
	for _, ref := range refs {
		if ref.Step == protocol.StepAccept || ref.Step == protocol.StepReview {
			return true
		}
	}
	return false
}

// stepTaskQueued reports whether a task row already exists for ref on this
// revision. A queued task can be claimed or reported even when the step is not
// ready yet, for example the second step of a pair task.
func stepTaskQueued(q deliveryQuerier, c protocol.Change, ref protocol.StepRef) (bool, error) {
	var exists int
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM delivery_step_tasks
		WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=?)`,
		c.ID, c.Revision, ref.Step, ref.For, boolInt(ref.AfterMerge)).Scan(&exists)
	return exists != 0, err
}

// checkStepReady refuses a queued step whose pipeline requirements have not
// passed. The refusal names the requirement that is missing.
func checkStepReady(tx *sql.Tx, c protocol.Change, p protocol.Pipeline, ref protocol.StepRef) error {
	evidence, err := changeEvidence(tx, c.ID)
	if err != nil {
		return err
	}
	if ready, missing := p.Ready(ref, c, evidence); !ready {
		return reject("%s is not ready: %s", ref, strings.Join(missing, "; "))
	}
	return nil
}

// claimNodeTask awards a queued task to the first eligible claimant or
// reporter. found is false when no node task exists for this step.
func claimNodeTask(tx *sql.Tx, c protocol.Change, ref protocol.StepRef, session, machine string, complete bool) (found bool, err error) {
	return checkNodeTask(tx, c, ref, session, machine, complete, true)
}

func checkNodeTask(tx *sql.Tx, c protocol.Change, ref protocol.StepRef, session, machine string, complete, claim bool) (found bool, err error) {
	var owner, claimed string
	err = tx.QueryRow(`SELECT owner_node,claimed_by FROM delivery_step_tasks
		WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=?`,
		c.ID, c.Revision, ref.Step, ref.For, boolInt(ref.AfterMerge)).Scan(&owner, &claimed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var project, worker, harness, node, agent string
	var online int
	err = tx.QueryRow(`SELECT `+sessionRepoSQL+`,s.worker,s.online,s.harness,s.node_id,COALESCE(s.agent_id,'')
		FROM sessions s WHERE s.id=?`, session).Scan(&project, &worker, &online, &harness, &node, &agent)
	if errors.Is(err, sql.ErrNoRows) {
		return true, reject("unknown session %q", session)
	}
	if err != nil {
		return true, err
	}
	allowedOwner := project == owner
	if owner == mergerTaskOwner {
		var n int
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM repos WHERE id=? AND merger_session=?)`, c.Project, session).Scan(&n); err != nil {
			return true, err
		}
		allowedOwner = n != 0
	}
	if owner == callerTaskOwner {
		if allowedOwner, err = sessionActsForCaller(tx, c, ref, session); err != nil {
			return true, err
		}
	}
	if owner == delegateTaskOwner {
		allowedOwner, err = delegateMayAct(tx, c, ref, project, agent)
		if err != nil {
			return true, err
		}
	}
	// The CTO is never a step owner, except for the one caller step the caller
	// named it for: that step is claimed for its session.
	namedCTO := harness == "cto" && owner == callerTaskOwner && claimed == session
	if node != machine || !allowedOwner || worker != "" || online == 0 || harness == "owner" || harness == "bot" || (harness == "cto" && !namedCTO) || (claimed != "" && claimed != session) {
		return true, reject("%s is owned by node %s", ref, owner)
	}
	if !claim {
		return true, nil
	}
	// A report ends the task: its evidence is the record. A node step also
	// leaves a mark, so the node stays barred from the caller's steps.
	if complete {
		if !strings.HasPrefix(owner, "/") {
			if err := stateSet(tx, stepNodePrefix+c.ID+"/"+owner, "1", time.Now().UnixNano()); err != nil {
				return true, err
			}
		}
		return true, endStepTasks(tx, `t.change_id=? AND t.revision=? AND t.step=? AND t.for_step=? AND t.after_merge=?`,
			c.ID, c.Revision, ref.Step, ref.For, boolInt(ref.AfterMerge))
	}
	_, err = tx.Exec(`UPDATE delivery_step_tasks SET claimed_by=?
		WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=?`,
		session, c.ID, c.Revision, ref.Step, ref.For, boolInt(ref.AfterMerge))
	return true, err
}

// delegateMayAct says whether a session of repo project, or of agent, is one of
// the delegates of the approval step ref.
func delegateMayAct(tx *sql.Tx, c protocol.Change, ref protocol.StepRef, project, agent string) (bool, error) {
	var allowed bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM delivery_step_tasks t, json_each(t.delegates) d
		WHERE t.change_id=? AND t.revision=? AND t.step=? AND t.for_step=? AND t.after_merge=? AND d.value IN (?,?))`,
		c.ID, c.Revision, ref.Step, ref.For, boolInt(ref.AfterMerge), project, "agent:"+agent).Scan(&allowed)
	return allowed, err
}

// claimDirectOwnerApproval records an owner approval reported in the caller's
// own session, or in a session of an allowed delegate. It is never used for
// an owner-only written approval.
func claimDirectOwnerApproval(tx *sql.Tx, c protocol.Change, ref protocol.StepRef, session, machine string) (bool, error) {
	var owner string
	err := tx.QueryRow(`SELECT owner_node FROM delivery_step_tasks
		WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=?`,
		c.ID, c.Revision, ref.Step, ref.For, boolInt(ref.AfterMerge)).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if owner != delegateTaskOwner {
		return true, reject("%s is not an open delegated approval", ref)
	}
	var project, worker, harness, node, agent string
	var online int
	err = tx.QueryRow(`SELECT `+sessionRepoSQL+`,s.worker,s.online,s.harness,s.node_id,COALESCE(s.agent_id,'')
		FROM sessions s WHERE s.id=?`, session).Scan(&project, &worker, &online, &harness, &node, &agent)
	if err != nil {
		return true, err
	}
	allowed := session == c.Caller
	if !allowed {
		if allowed, err = delegateMayAct(tx, c, ref, project, agent); err != nil {
			return true, err
		}
	}
	if !allowed || node != machine || worker != "" || online == 0 || harness == "owner" || harness == "bot" || harness == "cto" {
		return true, reject("session %s cannot report this delegated owner approval", session)
	}
	return true, endStepTasks(tx, `t.change_id=? AND t.revision=? AND t.step=? AND t.for_step=? AND t.after_merge=?`,
		c.ID, c.Revision, ref.Step, ref.For, boolInt(ref.AfterMerge))
}

// ClaimStep reserves a ready node task without recording evidence. The
// gateway checks the reporting machine and current commit in the transaction.
func (s *Store) ClaimStep(machine string, q protocol.StepClaimRequest) (protocol.StepClaimResult, error) {
	if err := q.Validate(); err != nil {
		return protocol.StepClaimResult{}, reject("%s", err.Error())
	}
	initial, ok, err := queryChange(s.db, `id=?`, q.ChangeID)
	if err != nil {
		return protocol.StepClaimResult{}, err
	}
	if !ok {
		return protocol.StepClaimResult{}, reject("unknown change %q", q.ChangeID)
	}
	p, err := s.deliveryPipeline(initial.Project)
	if err != nil {
		return protocol.StepClaimResult{}, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return protocol.StepClaimResult{}, err
	}
	defer tx.Rollback()
	c, ok, err := queryChange(tx, `id=?`, q.ChangeID)
	if err != nil {
		return protocol.StepClaimResult{}, err
	}
	if !ok {
		return protocol.StepClaimResult{}, reject("unknown change %q", q.ChangeID)
	}
	want := c.HeadCommit
	if q.AfterMerge {
		want = c.MergedCommit
	}
	if (q.AfterMerge && c.State != protocol.ChangeMerged) || (!q.AfterMerge && c.State != protocol.ChangeOpen) || q.Commit != want {
		return protocol.StepClaimResult{}, reject("%s is not open on the requested commit", q.StepRef)
	}
	if err := checkApprovalTaskPolicy(tx, c, p, q.StepRef); err != nil {
		return protocol.StepClaimResult{}, err
	}
	queued, err := stepTaskQueued(tx, c, q.StepRef)
	if err != nil {
		return protocol.StepClaimResult{}, err
	}
	if queued {
		if err := checkStepReady(tx, c, p, q.StepRef); err != nil {
			return protocol.StepClaimResult{}, err
		}
	}
	if q.Reviewer != "" {
		if err := nameStepReviewer(tx, c, p, machine, q); err != nil {
			return protocol.StepClaimResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return protocol.StepClaimResult{}, err
		}
		return protocol.StepClaimResult{Claimed: true, SessionID: q.Reviewer, Reviewer: q.Reviewer}, nil
	}
	if err := reopenReporterTask(tx, c, p, q.StepRef, "", q.SessionID, s.now().Unix()); err != nil {
		return protocol.StepClaimResult{}, err
	}
	found, err := claimNodeTask(tx, c, q.StepRef, q.SessionID, machine, false)
	if err != nil {
		return protocol.StepClaimResult{}, err
	}
	if !found {
		return protocol.StepClaimResult{}, missingTaskError(tx, c, q.StepRef, "no ready node task for %s")
	}
	if err := retireStepMessages(tx, c.ID); err != nil {
		return protocol.StepClaimResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return protocol.StepClaimResult{}, err
	}
	return protocol.StepClaimResult{Claimed: true, SessionID: q.SessionID}, nil
}

// nameStepReviewer lets the caller of a change hand one accept or review step
// to another session, such as the CTO or the chief of staff, who then reports
// it as itself. The step task is claimed for the reviewer: the claim is what
// lets only that session report it, and it ends with the revision, as every
// task does. The caller and the sessions of its agent cannot be named, so the
// caller cannot pass its own change this way.
func nameStepReviewer(tx *sql.Tx, c protocol.Change, p protocol.Pipeline, machine string, q protocol.StepClaimRequest) error {
	step, ok := p.Find(q.StepRef)
	if !ok || step.Owner.Kind != protocol.OwnerCaller {
		return reject("a reviewer can be named only for a step the caller owns; %s is not one", q.StepRef)
	}
	var node string
	err := tx.QueryRow(`SELECT node_id FROM sessions WHERE id=?`, q.SessionID).Scan(&node)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && node != machine) {
		return reject("session %q is not on this machine", q.SessionID)
	}
	if err != nil {
		return err
	}
	holder, err := resolveCallerHolder(tx, c.Caller, q.Step)
	if err != nil {
		return err
	}
	byParent := holder.byParent
	acts, err := sessionActsForCaller(tx, c, q.StepRef, q.SessionID)
	if err != nil {
		return err
	}
	// A merger's step is its parent's to report or hand on: the merger names
	// nobody, so it never chooses who judges the change it merges.
	if !acts && byParent {
		return callerStepRefusal(tx, c, q.StepRef)
	}
	if !acts {
		return reject("%s is owned by the caller: only the caller names its reviewer", q.StepRef)
	}
	var worker, harness string
	err = tx.QueryRow(`SELECT worker,harness FROM sessions WHERE id=?`, q.Reviewer).Scan(&worker, &harness)
	if errors.Is(err, sql.ErrNoRows) {
		return reject("unknown reviewer session %q", q.Reviewer)
	}
	if err != nil {
		return err
	}
	if worker != "" || harness == "owner" || harness == "bot" {
		return reject("reviewer %s must be an agent session or the CTO, not a worker or the owner", q.Reviewer)
	}
	same, err := sessionActsForCaller(tx, c, q.StepRef, q.Reviewer)
	if err != nil {
		return err
	}
	// The merger and its agent's sessions do not act on the step, and still may
	// not be named.
	if byParent && !same {
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions r, sessions m WHERE r.id=? AND m.id=?
			AND (r.id=m.id OR (m.agent_id<>'' AND r.agent_id=m.agent_id)))`, q.Reviewer, c.Caller).Scan(&same); err != nil {
			return err
		}
	}
	if same {
		return reject("reviewer %s acts for the caller of %s: name a session of another agent, so the caller does not pass its own change", q.Reviewer, c.ID)
	}
	res, err := tx.Exec(`UPDATE delivery_step_tasks SET claimed_by=?
		WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=? AND owner_node=?`,
		q.Reviewer, c.ID, c.Revision, q.Step, q.For, boolInt(q.AfterMerge), callerTaskOwner)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return reject("no open caller task for %s", q.StepRef)
	}
	return retireStepMessages(tx, c.ID)
}

func (s *Store) stepContract(project, step string) string {
	snap, err := s.SettingsSnapshot()
	if err != nil {
		return "contract: unavailable"
	}
	key := "delivery.contract." + step
	text := protocol.NeutralizeMarkers(snap.String(key, settings.Where{Repo: project}))
	// The accept and review steps check the diff against the project's bar.
	if step == protocol.StepAccept || step == protocol.StepReview {
		if rules, err := s.BarRules(project); err == nil {
			if bar := protocol.BarStepSection(rules); bar != "" {
				text += "\n" + bar
			}
		}
	}
	return "contract:\n  " + strings.ReplaceAll(text, "\n", "\n  ")
}
func (s *Store) stepContracts(project string, refs []protocol.StepRef) string {
	var lines []string
	for _, ref := range refs {
		lines = append(lines, "step: "+ref.String()+"\n"+s.stepContract(project, ref.Step))
	}
	return strings.Join(lines, "\n")
}

// callerOnlyHolds tells which caller step tasks are kept from the dispatch.
type callerOnlyHolds struct {
	s       *Store
	cutoff  int64
	changes map[string][2]string // change -> project, caller session
	shared  map[string]bool
}

// callerOnlyHold keeps a caller step quiet while it is young, in a project
// whose steps all belong to the caller. That caller does its own steps and
// reports each one at once, so a notice for each would only be noise (a batch
// of 25 changes made 9 messages). The task still exists: it lets any session of
// the agent act, and it is what the stuck check, the wake and the waiting-work log read.
// The first notice goes out once the task has waited as long as one reminder
// interval. A pipeline with a step owned by someone else is not held, and
// reminders off (cutoff 0) hold such a task until the stuck check takes over.
// An urgent task is never held.
func (s *Store) callerOnlyHold(reminderCutoff int64) *callerOnlyHolds {
	return &callerOnlyHolds{s: s, cutoff: reminderCutoff, changes: map[string][2]string{}, shared: map[string]bool{}}
}

// holds says whether the notice of this task to the session is held. Only the
// caller session itself is held back: another session of its agent, offered the
// task because the caller is gone, hears of it at once.
func (h *callerOnlyHolds) holds(change, owner string, createdAt int64, session string) bool {
	if owner != callerTaskOwner {
		return false
	}
	if h.cutoff != 0 && createdAt*int64(time.Second) <= h.cutoff {
		return false
	}
	info, ok := h.changes[change]
	if !ok {
		if err := h.s.db.QueryRow(`SELECT project,caller FROM delivery_changes WHERE id=?`, change).Scan(&info[0], &info[1]); err != nil {
			return false
		}
		h.changes[change] = info
	}
	project := info[0]
	if session != info[1] {
		return false
	}
	shared, ok := h.shared[project]
	if !ok {
		p, err := h.s.deliveryPipeline(project)
		if err != nil {
			return false
		}
		for _, step := range p.Steps {
			if step.Owner.Kind != protocol.OwnerCaller && step.Owner.Kind != protocol.OwnerNone {
				shared = true
				break
			}
		}
		h.shared[project] = shared
	}
	return !shared
}

type noticeMessage struct {
	state     string
	createdAt int64
}

func loadNoticeMessages(q deliveryQuerier, ids []string) (map[string]noticeMessage, error) {
	out := map[string]noticeMessage{}
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	rows, err := q.Query(`SELECT id,state,created_at FROM messages WHERE id IN (`+marks+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var m noticeMessage
		if err := rows.Scan(&id, &m.state, &m.createdAt); err != nil {
			return nil, err
		}
		out[id] = m
	}
	return out, rows.Err()
}

func (s *Store) callerStepTaskTargets(cutoff int64, snap *callerSnapshot) ([]nodeTaskTarget, error) {
	rows, err := s.db.Query(`SELECT t.change_id,t.revision,t.step,t.for_step,t.after_merge,t.owner_node,t.urgent,t.created_at,c.caller,c.project,t.notices
		FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id AND c.revision=t.revision
		WHERE `+s.stepNotWaitingAt()+` AND t.claimed_by='' AND c.state IN ('open','merged') AND t.owner_node=?`, callerTaskOwner)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		target nodeTaskTarget
		notice string
	}
	var candidates []candidate
	var ids []string
	for rows.Next() {
		var c candidate
		var caller, project, notices string
		var after, urgent int
		if err := rows.Scan(&c.target.id, &c.target.revision, &c.target.ref.Step, &c.target.ref.For, &after, &c.target.owner, &urgent, &c.target.createdAt, &caller, &project, &notices); err != nil {
			rows.Close()
			return nil, err
		}
		c.target.ref.AfterMerge = after != 0
		c.target.urgent = urgent != 0
		c.target.session = snap.offeredSession(snap.holder(caller, c.target.ref.Step), c.target.id, project)
		if c.target.session == "" {
			continue
		}
		var links map[string]string
		if err := json.Unmarshal([]byte(notices), &links); err != nil {
			rows.Close()
			return nil, err
		}
		c.notice, c.target.wasNotified = links[c.target.session]
		if c.notice != "" {
			ids = append(ids, c.notice)
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	messages, err := loadNoticeMessages(s.db, ids)
	if err != nil {
		return nil, err
	}
	var out []nodeTaskTarget
	for _, c := range candidates {
		m, ok := messages[c.notice]
		c.target.isReminder = ok && m.state != "expired"
		if !(c.target.ref.Step == protocol.StepVerify && c.target.ref.AfterMerge && cutoff != 0) && c.target.isReminder && (cutoff == 0 || m.createdAt >= cutoff) {
			continue
		}
		out = append(out, c.target)
	}
	return out, nil
}
