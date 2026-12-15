package delivery

// The delivery pipeline (decision 0057, docs/design/delivery-pipeline.md):
// the gateway stores changes, revisions and evidence, and routes ready steps
// assigned to graph nodes. A merge pass is refused until its required
// evidence has passed.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// Page sizes of change.list.
const (
	changeListDefault = 25
	changeListMax     = 100
)

const changeColumns = `id, project, machine, branch, target_branch, base_commit, head_commit, uncommitted, revision, origin, caller, title, difficulty, state, merged_commit, created_at, updated_at, risk, sensitive_path, done`

// DeliveryNeedsPush reports whether a step owner runs on a different machine
// than the worker's branch, so the branch must reach origin first. It exposes
// no machine or session identities.
func (s *Store) DeliveryNeedsPush(project, machine, caller string) (bool, error) {
	p, err := s.Pipeline(project)
	if err != nil {
		return false, err
	}
	if caller != "" {
		session, ok, err := s.Session(caller)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, reject("unknown caller session %q", caller)
		}
		if session.Node != machine {
			return true, nil
		}
	}
	seen := map[string]bool{}
	merger := false
	for _, step := range p.Steps {
		if step.Owner.Kind == protocol.OwnerMerger {
			merger = true
			continue
		}
		if step.Owner.Kind != protocol.OwnerNode || seen[step.Owner.Node] {
			continue
		}
		seen[step.Owner.Node] = true
		var found int
		err := s.db.QueryRow(`SELECT EXISTS(
			SELECT 1 FROM sessions s
			WHERE `+sessionRepoSQL+`=? AND s.node_id<>? AND s.worker=''
			AND s.harness NOT IN ('owner','bot','cto')
			UNION ALL SELECT 1 FROM projects WHERE name=? AND node_id<>? AND graph_excluded<>1)`,
			step.Owner.Node, machine, step.Owner.Node, machine).Scan(&found)
		if err != nil {
			return false, err
		}
		if found != 0 {
			return true, nil
		}
	}
	if !merger {
		return false, nil
	}
	return s.mergerOnOtherMachine(project, machine)
}

// mergerOnOtherMachine reports whether the project's merger runs on a machine
// other than machine. The merger fetches change branches from origin, so the
// branch must be pushed when it does not run here.
func (s *Store) mergerOnOtherMachine(project, machine string) (bool, error) {
	var found int
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM repos WHERE id=? AND merger_session<>'' AND merger_node<>'' AND merger_node<>?)`,
		project, machine).Scan(&found)
	return found != 0, err
}

// Pipeline resolves the ordered delivery settings and overlays graph
// assignments. A project with no graph node gets the network values.

const mergeQueueFailRuns = 3

// TrainRunNoticeTx tracks consecutive failed test runs on a project's merge
// queue. Every change in a batch cites the same run, so a run counts once. A
// known flake does not count, and a pass resets the counter. At
// mergeQueueFailRuns consecutive failures, it sends one idempotent notice to
// the project's online lead (or CTO fallback).
func (s *Store) TrainRunNoticeTx(tx *sql.Tx, project string, e protocol.Evidence, now time.Time) error {
	run := e.Fields[protocol.FieldRun]
	if run == "" {
		run = e.Commit
	}
	switch {
	case e.Result == protocol.StepResultPass:
		_, err := tx.Exec(`UPDATE repos SET train_fails=0,train_last_run=? WHERE id=?`, run, project)
		return err
	case e.Result != protocol.StepResultFail || e.Fields[protocol.FieldFlake] == protocol.FieldYes:
		return nil
	}
	var fails int
	var last string
	err := tx.QueryRow(`SELECT train_fails,train_last_run FROM repos WHERE id=?`, project).Scan(&fails, &last)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if run != "" && run == last && fails > 0 {
		return nil
	}
	fails++
	if _, err := tx.Exec(`INSERT INTO repos(id,display_name,created_at,updated_at,train_fails,train_last_run) VALUES(?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET train_fails=excluded.train_fails,train_last_run=excluded.train_last_run`,
		project, project, now.UnixNano(), now.UnixNano(), fails, run); err != nil {
		return err
	}
	if fails < mergeQueueFailRuns {
		return nil
	}
	ref := fmt.Sprintf("merge_queue:%s:%s", project, run)
	if run == "" {
		ref = fmt.Sprintf("merge_queue:%s:%d", project, fails)
	}
	body := fmt.Sprintf("The %s merge queue failed %d test runs in a row (last run: %s).", project, fails, run)
	_, _, err = s.deps.SendToLeadOrCTOTx(tx, project, "", ref, body)
	return err
}

func (s *Store) Pipeline(project string) (protocol.Pipeline, error) {
	repo, snap, err := s.deps.RepoContext(project)
	if err != nil {
		return protocol.Pipeline{}, err
	}
	p, err := protocol.PipelineFromSettings(snap, repo)
	if err != nil {
		return protocol.Pipeline{}, err
	}
	return p, p.Validate()
}

// deliveryEdgeStep maps an assignment edge to the step it owns. deploys is
// the existing deploy owner edge. The same owner handles both test phases.

// Session is what the delivery frames need of a session: its
// machine, harness and model, and the session that started it when it is a
// worker.
type Session struct {
	Node, Harness, Model, WorkerOwner string
}

func (s *Store) Session(id string) (Session, bool, error) {
	var d Session
	var worker string
	err := s.db.QueryRow(`SELECT s.node_id, s.harness, s.model, s.worker FROM sessions s JOIN nodes n ON n.id = s.node_id WHERE s.id = ?`, id).Scan(&d.Node, &d.Harness, &d.Model, &worker)
	if errors.Is(err, sql.ErrNoRows) {
		return d, false, nil
	}
	if err != nil {
		return d, false, err
	}
	if worker != "" {
		var w protocol.WorkerInfo
		if json.Unmarshal([]byte(worker), &w) == nil {
			d.WorkerOwner = w.Owner
		}
	}
	return d, true, nil
}

// family is the model maker of the session, for independence.
func (d Session) Family() string {
	if d.Model == "" {
		return ""
	}
	return protocol.ModelFamily(d.Harness, d.Model)
}

// checkSubmitter checks that machine may submit q: the session is on this
// machine, or q is the hand-back of a worker on this machine that the session
// started (the caller may be on another machine; the branch is here). A
// session submits only its own work.
func (s *Store) checkSubmitter(machine string, q protocol.ChangeSubmitRequest) error {
	if q.Origin.Kind == protocol.OriginSession && q.Origin.SessionID != q.SessionID {
		return reject("a session submits its own work: origin session_id must be %s", q.SessionID)
	}
	who, ok, err := s.Session(q.SessionID)
	if err != nil {
		return err
	}
	if ok && who.Node == machine {
		return nil
	}
	if q.Origin.Kind == protocol.OriginWorker && q.Origin.SessionID != "" {
		w, ok, err := s.Session(q.Origin.SessionID)
		if err != nil {
			return err
		}
		if ok && w.Node == machine && w.WorkerOwner == q.SessionID {
			return nil
		}
	}
	return reject("session %q is not on this machine", q.SessionID)
}

// fillOrigin adds the author's model from its session record when the submit
// did not name it, and the model maker.
func (s *Store) fillOrigin(o *protocol.ChangeOrigin) error {
	harness := ""
	if o.SessionID != "" {
		d, ok, err := s.Session(o.SessionID)
		if err != nil {
			return err
		}
		if ok {
			harness = d.Harness
			if o.Model == "" {
				o.Model = d.Model
			}
		}
	}
	if o.ModelFamily == "" && o.Model != "" {
		o.ModelFamily = protocol.ModelFamily(harness, o.Model)
	}
	return nil
}

// SubmitChange stores change.submit from machine. Without a change ID, the
// open change of the project and branch takes the new head, or a new change
// starts. With one, that change follows the work to its branch. A new head
// commit makes a new revision, whose author is the submit's origin. Fields the
// submit gives replace stored ones; the caller and the base commit stay.
func (s *Store) SubmitChange(machine string, q protocol.ChangeSubmitRequest) (protocol.ChangeSubmitResult, error) {
	if err := q.Validate(); err != nil {
		return protocol.ChangeSubmitResult{}, reject("%s", err.Error())
	}
	// A worker's daemon keeps the caller ID it started with. When that session
	// was replaced, the change and its step messages belong to its replacement.
	if live, ok, err := s.deps.LiveSession(s.db, q.SessionID); err != nil {
		return protocol.ChangeSubmitResult{}, err
	} else if ok && live != q.SessionID {
		if q.Origin.Kind == protocol.OriginSession && q.Origin.SessionID == q.SessionID {
			q.Origin.SessionID = live
		}
		q.SessionID = live
	}
	if err := s.checkSubmitter(machine, q); err != nil {
		return protocol.ChangeSubmitResult{}, err
	}
	if err := s.fillOrigin(&q.Origin); err != nil {
		return protocol.ChangeSubmitResult{}, err
	}
	// The worker's brief done list is kept with its start. A hand-back that
	// does not repeat it gets it from there, so grading follows the brief
	// (decision 0146).
	if len(q.Done) == 0 && q.Origin.Kind == protocol.OriginWorker && q.Origin.SessionID != "" {
		q.Done = s.deps.StartDone(q.Origin.SessionID)
	}
	p, err := s.Pipeline(q.Project)
	if err != nil {
		return protocol.ChangeSubmitResult{}, err
	}
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return protocol.ChangeSubmitResult{}, err
	}
	defer tx.Rollback()
	var c protocol.Change
	var found bool
	if q.ChangeID != "" {
		if c, found, err = QueryChange(tx, `id = ?`, q.ChangeID); err != nil {
			return protocol.ChangeSubmitResult{}, err
		}
		if !found {
			return protocol.ChangeSubmitResult{}, reject("unknown change %q", q.ChangeID)
		}
		if q.SessionID != c.Caller {
			return protocol.ChangeSubmitResult{}, reject("change %s belongs to caller %s: ask the caller to submit it", c.ID, c.Caller)
		}
		if c.Project != q.Project {
			return protocol.ChangeSubmitResult{}, reject("change %s is for project %s, not %s", c.ID, c.Project, q.Project)
		}
	} else if c, found, err = QueryChange(tx, `project = ? AND branch = ? AND state = 'open'`, q.Project, q.Branch); err != nil {
		return protocol.ChangeSubmitResult{}, err
	}
	bumped, defectAdded := false, false
	if !found {
		c = protocol.Change{ID: protocol.NewID("ch"), Project: q.Project, Machine: machine, Branch: q.Branch, TargetBranch: q.TargetBranch,
			BaseCommit: q.BaseCommit, HeadCommit: q.HeadCommit, Uncommitted: q.Uncommitted, Revision: 1, Origin: q.Origin, Caller: q.SessionID,
			Title: q.Title, Difficulty: q.Difficulty, Risk: q.Risk, SensitivePath: q.SensitivePath, Done: q.Done, State: protocol.ChangeOpen, CreatedAt: now}
		if err := c.Validate(); err != nil {
			return protocol.ChangeSubmitResult{}, reject("%s", err.Error())
		}
		if err := WriteChange(tx, c, true); err != nil {
			return protocol.ChangeSubmitResult{}, err
		}
		if err := insertRevision(tx, c); err != nil {
			return protocol.ChangeSubmitResult{}, err
		}
		if q.Fixes != "" {
			if defectAdded, err = s.deps.FixDefectTx(tx, q.Fixes, q.FixesSeverity); err != nil {
				return protocol.ChangeSubmitResult{}, err
			}
		}
	} else {
		next, b, err := c.WithHead(q.Branch, q.HeadCommit, q.Uncommitted, now)
		if err != nil {
			return protocol.ChangeSubmitResult{}, reject("%s", err.Error())
		}
		bumped = b
		if next.Branch != c.Branch {
			other, taken, err := QueryChange(tx, `project = ? AND branch = ? AND state = 'open' AND id <> ?`, c.Project, next.Branch, c.ID)
			if err != nil {
				return protocol.ChangeSubmitResult{}, err
			}
			if taken {
				return protocol.ChangeSubmitResult{}, reject("branch %s of project %s already holds open change %s", next.Branch, c.Project, other.ID)
			}
		}
		next.Machine = machine
		// A worker's hand-back names the worker as the author, on a new
		// revision or on the head the change already has. A session that
		// continues a worker's change keeps that worker as the origin: the
		// session did not write the revision. Only a change the session
		// creates itself gets a session origin.
		switch {
		case q.Origin.Kind == protocol.OriginWorker:
			next.Origin = q.Origin
		case c.Origin.Kind == protocol.OriginWorker:
			next.Origin = c.Origin
		case bumped:
			next.Origin = q.Origin
		}
		if q.TargetBranch != "" {
			next.TargetBranch = q.TargetBranch
		}
		if next.BaseCommit == "" {
			next.BaseCommit = q.BaseCommit
		}
		if q.Title != "" {
			next.Title = q.Title
		}
		if q.Difficulty != "" {
			next.Difficulty = q.Difficulty
		}

		// A missing field from an older daemon or a later plain submit must
		// not erase a review requirement already recorded on this change.
		next.Risk = max(next.Risk, q.Risk)
		if q.SensitivePath != "" {
			next.SensitivePath = q.SensitivePath
		}
		if len(q.Done) > 0 {
			next.Done = q.Done
		}
		if ChangeDiffers(next, c) {
			next.UpdatedAt = now
			if err := next.Validate(); err != nil {
				return protocol.ChangeSubmitResult{}, reject("%s", err.Error())
			}
			if err := WriteChange(tx, next, false); err != nil {
				return protocol.ChangeSubmitResult{}, err
			}
			if bumped {
				if err := insertRevision(tx, next); err != nil {
					return protocol.ChangeSubmitResult{}, err
				}
			}
		}
		c = next
	}
	if q.DiffStat != "" {
		if err := setRevisionColumn(tx, c, "diff_stat", q.DiffStat); err != nil {
			return protocol.ChangeSubmitResult{}, err
		}
	}
	if q.HandbackCheck != nil {
		check, err := json.Marshal(q.HandbackCheck)
		if err != nil {
			return protocol.ChangeSubmitResult{}, err
		}
		if err := setRevisionColumn(tx, c, "handback_check", string(check)); err != nil {
			return protocol.ChangeSubmitResult{}, err
		}
	}
	if err := s.QueueSteps(tx, c, p, now); err != nil {
		return protocol.ChangeSubmitResult{}, err
	}
	if err := retireStepMessages(tx, c.ID); err != nil {
		return protocol.ChangeSubmitResult{}, err
	}
	// A session that submits its own change reads the next steps in the answer.
	var seen protocol.Message
	if !q.WithWorkerNotice && q.Origin.Kind != protocol.OriginWorker && q.SessionID == c.Caller {
		if seen, err = s.noticeSubmitterSteps(tx, c); err != nil {
			return protocol.ChangeSubmitResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return protocol.ChangeSubmitResult{}, err
	}
	if seen.ID != "" {
		s.logMessage(seen)
	}
	if defectAdded {
		s.deps.RefreshAfterAutoDefect()
	}
	view, err := s.ChangeView(c, p, false)
	return protocol.ChangeSubmitResult{Change: view, Bumped: bumped}, err
}

// ReportStep stores step.report from machine. The reporting session must be
// on machine; done_by must be a worker it started or the person directly
// approving a delegated step. With owner_words it records the owner's approval
// of an approval step, after finding the quote in its own record. The gateway
// fills the revision, who did the work with its model, and the independent
// field, then checks the evidence with Pipeline.Accepts. A merge pass marks the
// change merged, and done once every step after merge has passed; a close stops
// it.
// Stored evidence never changes: a merger's pass that confirms a merge the
// daemon saw from git is a newer report, and the pipeline reads that one.
func (s *Store) ReportStep(machine string, q protocol.StepReportRequest) (protocol.StepReportResult, error) {
	return s.reportStep(machine, q, false)
}

// ReportOwnerStep is the owner operation delivery_owner_answer: it completes an
// @owner step or an owner merge approval on the owner's quoted words, with no
// stored ask (decision 0196). The quote is checked by the daemon.
func (s *Store) ReportOwnerStep(machine string, q protocol.StepReportRequest, ownerWords string) (protocol.StepReportResult, error) {
	if strings.TrimSpace(ownerWords) == "" {
		return protocol.StepReportResult{}, reject("owner_words is required: quote what the owner typed")
	}
	return s.reportStep(machine, q, true)
}

// reportStepWaiting accepts the "waiting" result a session reports when a step
// cannot go ahead yet, as a merger does when the default branch is red. It
// records nothing and changes nothing: the step stays ready, its open task
// stays as it is, and the step keeps its own proof. The reply still names the
// step and the result, so the reporter sees what was accepted.
func (s *Store) reportStepWaiting(machine string, q protocol.StepReportRequest) (protocol.StepReportResult, error) {
	c, ok, err := QueryChange(s.db, `id=?`, q.ChangeID)
	if err != nil {
		return protocol.StepReportResult{}, err
	}
	if !ok {
		return protocol.StepReportResult{}, reject("unknown change %q", q.ChangeID)
	}
	p, err := s.Pipeline(c.Project)
	if err != nil {
		return protocol.StepReportResult{}, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return protocol.StepReportResult{}, err
	}
	defer tx.Rollback()
	c, _, err = QueryChange(tx, `id=?`, q.ChangeID)
	if err != nil {
		return protocol.StepReportResult{}, err
	}
	want := c.HeadCommit
	if q.AfterMerge {
		want = c.MergedCommit
	}
	if (q.AfterMerge && c.State != protocol.ChangeMerged) || (!q.AfterMerge && c.State != protocol.ChangeOpen) || q.Commit != want {
		return protocol.StepReportResult{}, reject("%s is not open on the requested commit", q.StepRef)
	}
	if err := s.checkApprovalTaskPolicy(tx, c, p, q.StepRef); err != nil {
		return protocol.StepReportResult{}, err
	}
	if err := checkStepReady(tx, c, p, q.StepRef); err != nil {
		return protocol.StepReportResult{}, err
	}
	found, err := CheckNodeTask(tx, c, q.StepRef, q.SessionID, machine, false, false, s.deps.MergerLeads)
	if err != nil {
		return protocol.StepReportResult{}, err
	}
	if !found {
		return protocol.StepReportResult{}, missingTaskError(tx, c, q.StepRef, "no ready node task for %s")
	}
	v, err := s.ChangeView(c, p, false)
	ev := protocol.Evidence{ChangeID: c.ID, Revision: c.Revision, StepRef: q.StepRef, Result: protocol.StepResultWaiting, Commit: q.Commit, Note: strings.TrimSpace(q.Note)}
	return protocol.StepReportResult{Evidence: ev, Change: v}, err
}

func (s *Store) reportStep(machine string, q protocol.StepReportRequest, ownerWordsApproval bool) (protocol.StepReportResult, error) {
	if err := q.Validate(); err != nil {
		return protocol.StepReportResult{}, reject("%s", err.Error())
	}
	if q.Result == protocol.StepResultWaiting {
		return s.reportStepWaiting(machine, q)
	}
	reporter, ok, err := s.Session(q.SessionID)
	if err != nil {
		return protocol.StepReportResult{}, err
	}
	if !ok || reporter.Node != machine {
		return protocol.StepReportResult{}, reject("session %q is not on this machine", q.SessionID)
	}
	if q.OwnerWords != "" && reporter.WorkerOwner != "" {
		return protocol.StepReportResult{}, reject("a worker cannot report owner_words")
	}
	wordsTypedIn := ""
	if q.OwnerWords != "" {
		found, err := s.deps.FindOwnerWords(q.OwnerWords)
		if err != nil {
			return protocol.StepReportResult{}, err
		}
		if !found.Found {
			return protocol.StepReportResult{}, reject("owner_words were not found in what the owner typed in any session in the last %d hours, so nothing was recorded: quote his exact words", int(protocol.OwnerWordsWindow.Hours()))
		}
		wordsTypedIn, q.DoneBy, ownerWordsApproval = found.Session, protocol.EvidenceByOwner, true
	}
	by, doer, reportedBy := q.SessionID, reporter, ""
	if q.Result == protocol.StepResultClose && q.DoneBy != "" {
		return protocol.StepReportResult{}, reject("a close is reported by the session itself: leave done_by out")
	}
	directOwner := q.DoneBy == protocol.EvidenceByOwner
	if directOwner {
		by, doer, reportedBy = protocol.EvidenceByOwner, Session{}, q.SessionID
	} else if q.DoneBy != "" && q.DoneBy != q.SessionID {
		w, ok, err := s.Session(q.DoneBy)
		if err != nil {
			return protocol.StepReportResult{}, err
		}
		if !ok || w.WorkerOwner != q.SessionID {
			return protocol.StepReportResult{}, reject("done_by %q is not a worker that session %s started", q.DoneBy, q.SessionID)
		}
		by, doer, reportedBy = q.DoneBy, w, q.SessionID
	}
	c, ok, err := QueryChange(s.db, `id = ?`, q.ChangeID)
	if err != nil {
		return protocol.StepReportResult{}, err
	}
	if !ok {
		return protocol.StepReportResult{}, reject("unknown change %q", q.ChangeID)
	}
	p, err := s.Pipeline(c.Project)
	if err != nil {
		return protocol.StepReportResult{}, err
	}
	now := s.now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return protocol.StepReportResult{}, err
	}
	defer tx.Rollback()
	// Read the change again in the transaction: a submit may have moved its
	// head since.
	if c, _, err = QueryChange(tx, `id = ?`, q.ChangeID); err != nil {
		return protocol.StepReportResult{}, err
	}
	if p, err = taskOwners(tx, c, p); err != nil {
		return protocol.StepReportResult{}, err
	}
	// The caller of a change (or the owner) may close it at any step, even when
	// the step is owned by another node and is not ready yet. The report is
	// still checked against the pipeline, revision and commit by Accepts, but
	// the caller does not own the step and does not claim it. A caller that is
	// gone hands its change to the session that stands for it, which may close
	// it too, never pass an approval.
	closeAnyStep := q.Result == protocol.StepResultClose && (q.SessionID == c.Caller || reporter.Harness == "owner")
	if q.Result == protocol.StepResultClose && !closeAnyStep {
		if closeAnyStep, err = SessionStandsForGoneCaller(tx, c, q.StepRef, q.SessionID, s.deps.MergerLeads); err != nil {
			return protocol.StepReportResult{}, err
		}
	}
	if closeAnyStep {
		by, doer, reportedBy = q.SessionID, reporter, ""
	}
	// A released change's verify step is an owner check: the owner tries it
	// from the TUI and reports pass or fail as themselves, without being the
	// caller or the step's owner.
	ownerVerify := directOwner && reporter.Harness == "owner" && c.State == protocol.ChangeMerged && q.StepRef == (protocol.StepRef{Step: protocol.StepVerify, AfterMerge: true})
	// The owner's quoted words stand where his written approval stood: matched
	// above for a step report (decision 0213), and by the daemon for
	// delivery_owner_answer (decision 0196).
	ownerWordsApproval = ownerWordsApproval && directOwner
	if !closeAnyStep {
		if !ownerWordsApproval {
			if err := s.checkApprovalTaskPolicy(tx, c, p, q.StepRef); err != nil {
				return protocol.StepReportResult{}, err
			}
		}
		if step, ok := p.Find(q.StepRef); ok {
			if directOwner && !ownerVerify && (step.Owner.Kind != protocol.OwnerDelegate || step.Step != protocol.StepApprove) &&
				!(ownerWordsApproval && step.Owner.Kind == protocol.OwnerPerson) {
				return protocol.StepReportResult{}, reject("direct owner approval is only for a delegated approval step, an after-merge verify, or an @owner step with the owner's quoted words")
			}
			switch step.Owner.Kind {
			case protocol.OwnerCaller:
				if !ownerVerify {
					acts, err := SessionActsForCaller(tx, c, q.StepRef, q.SessionID, s.deps.MergerLeads)
					if err != nil {
						return protocol.StepReportResult{}, err
					}
					if !acts {
						return protocol.StepReportResult{}, CallerStepRefusal(tx, c, q.StepRef, s.deps.MergerLeads)
					}
				}
			case protocol.OwnerPerson:
				if !ownerWordsApproval {
					return protocol.StepReportResult{}, reject("%s is owned by the person: quote the owner's words to complete it", q.StepRef)
				}
			case protocol.OwnerGitHub:
				return protocol.StepReportResult{}, reject("%s is owned by GitHub", q.StepRef)
			case protocol.OwnerDelegate:
				if q.DoneBy != "" && q.DoneBy != q.SessionID && !directOwner {
					return protocol.StepReportResult{}, reject("a delegate reports its own approval")
				}
			}
		} else if directOwner {
			return protocol.StepReportResult{}, reject("the approval step is not in this pipeline")
		}
	}
	fields := map[string]string{}
	for k, v := range q.Fields {
		fields[k] = v
	}
	family := doer.Family()
	fields[protocol.FieldIndependent] = protocol.IndependenceOf(c.Origin, by, family)
	if wordsTypedIn != "" {
		fields[protocol.FieldOwnerWordsSession] = wordsTypedIn
	}
	e := protocol.Evidence{ChangeID: c.ID, Revision: c.Revision, StepRef: q.StepRef, Result: q.Result, Commit: q.Commit, Fields: fields,
		By: by, ReportedBy: reportedBy, ByModel: doer.Model, ByModelFamily: family, Note: q.Note, At: now}
	// The daemon may have recorded this merge from git already. A merge pass
	// for the same merged commit confirms it: the report is checked as the
	// merge of the open change, and the change keeps its merged commit.
	confirm := false
	if q.Step == protocol.StepMerge && q.Result == protocol.StepResultPass && (c.State == protocol.ChangeMerged || c.State == protocol.ChangeDone) {
		evidence, err := ChangeEvidence(tx, c.ID)
		if err != nil {
			return protocol.StepReportResult{}, err
		}
		confirm = externalMergeRecorded(evidence, c) && q.Fields[protocol.FieldMergedCommit] == c.MergedCommit
	}
	beforeMerge := c
	if confirm {
		beforeMerge.State, beforeMerge.MergedCommit = protocol.ChangeOpen, ""
	}
	if err := p.Accepts(beforeMerge, e); err != nil {
		return protocol.StepReportResult{}, reject("%s", err.Error())
	}
	if q.Step == protocol.StepMerge && q.Result == protocol.StepResultPass {
		if q.MergeContainsHead == nil {
			return protocol.StepReportResult{}, reject("merge_contains_head proof is required")
		}
		if !*q.MergeContainsHead {
			return protocol.StepReportResult{}, reject("merge refused: daemon could not verify merged_commit %s exists and contains change head %s", q.Fields[protocol.FieldMergedCommit], c.HeadCommit)
		}
	}
	if err := checkMergeReady(tx, p, c, e); err != nil {
		return protocol.StepReportResult{}, err
	}
	var found bool
	if !closeAnyStep {
		queued, err := stepTaskQueued(tx, c, q.StepRef)
		if err != nil {
			return protocol.StepReportResult{}, err
		}
		if queued {
			if err := checkStepReady(tx, c, p, q.StepRef); err != nil {
				return protocol.StepReportResult{}, err
			}
		}
		switch {
		case ownerVerify:
			// The owner check is reported on its own, not claimed as a task.
			found = false
		case ownerWordsApproval:
			// The owner's words are the approval. An @owner step has no task;
			// whoever held a delegated one has nothing left to do.
			found = true
			err = EndStepTasks(tx, `t.change_id=? AND t.revision=? AND t.step=? AND t.for_step=? AND t.after_merge=?`,
				c.ID, c.Revision, q.Step, q.For, boolInt(q.AfterMerge))
		case directOwner:
			found, err = claimDirectOwnerApproval(tx, c, q.StepRef, q.SessionID, machine)
		default:
			if confirm {
				// The daemon closed this merge task when it saw the merge.
				// The merger that confirms it takes the task back.
				if err := reopenStepTask(tx, c, p, q.StepRef, "", now); err != nil {
					return protocol.StepReportResult{}, err
				}
			}
			if err := reopenReporterTask(tx, c, p, q.StepRef, q.Commit, q.SessionID, now); err != nil {
				return protocol.StepReportResult{}, err
			}
			found, err = ClaimNodeTask(tx, c, q.StepRef, q.SessionID, machine, true, s.deps.MergerLeads)
		}
		if err != nil {
			return protocol.StepReportResult{}, err
		}
		if step, ok := p.Find(q.StepRef); !found && ok && (step.Owner.Kind == protocol.OwnerNode || step.Owner.Kind == protocol.OwnerDelegate || step.Owner.Kind == protocol.OwnerMerger) {
			return protocol.StepReportResult{}, missingTaskError(tx, c, q.StepRef, "%s has not reached its owner")
		}
	}
	if err := InsertEvidence(tx, e); err != nil {
		return protocol.StepReportResult{}, err
	}
	if len(q.Friction) > 0 {
		if err := s.deps.InsertFrictionTx(tx, protocol.FrictionReportRequest{SessionID: q.SessionID, Project: c.Project, ChangeID: c.ID,
			Harness: reporter.Harness, Model: reporter.Model, Entries: q.Friction}, now); err != nil {
			return protocol.StepReportResult{}, err
		}
	}
	if e.Step == protocol.StepMerge && e.Result == protocol.StepResultPass {
		if err := s.insertTrainTipPostMergeTest(tx, c, p, e, now); err != nil {
			return protocol.StepReportResult{}, err
		}
	}
	if e.Step == protocol.StepTest {
		if err := s.TrainRunNoticeTx(tx, c.Project, e, s.now().UTC()); err != nil {
			return protocol.StepReportResult{}, err
		}
	}
	defectAdded, err := s.deps.AutoDefectFromReport(tx, c, e)
	if err != nil {
		return protocol.StepReportResult{}, err
	}
	if err := s.deps.NoteReworkCauseTx(tx, c, e); err != nil {
		return protocol.StepReportResult{}, err
	}
	if found && q.Step == protocol.StepApprove {
		if err := dismissStepInbox(tx, c, q.StepRef, s.now().UnixNano()); err != nil {
			return protocol.StepReportResult{}, err
		}
	}
	next := c
	switch {
	case e.Result == protocol.StepResultClose:
		next.State = protocol.ChangeStopped
	case e.Step == protocol.StepMerge && e.Result == protocol.StepResultPass:
		next.State, next.MergedCommit = protocol.ChangeMerged, e.Fields[protocol.FieldMergedCommit]
	}
	if next.State == protocol.ChangeMerged {
		evidence, err := ChangeEvidence(tx, c.ID)
		if err != nil {
			return protocol.StepReportResult{}, err
		}
		if afterMergeDone(p, next, evidence) {
			next.State = protocol.ChangeDone
		}
	}
	if ChangeDiffers(next, c) {
		next.UpdatedAt = now
		if err := WriteChange(tx, next, false); err != nil {
			return protocol.StepReportResult{}, err
		}
	}
	var closedSessions []string
	if next.State == protocol.ChangeStopped {
		if closedSessions, err = closeStepTasks(tx, c); err != nil {
			return protocol.StepReportResult{}, err
		}
	}
	if err := s.QueueSteps(tx, next, p, now); err != nil {
		return protocol.StepReportResult{}, err
	}
	if err := retireStepMessages(tx, c.ID); err != nil {
		return protocol.StepReportResult{}, err
	}
	var notices []protocol.Message
	if found && (e.Result != protocol.StepResultPass || next.State == protocol.ChangeDone) {
		notice, err := s.stepResultNoticeTx(tx, next, e)
		if err != nil {
			return protocol.StepReportResult{}, err
		}
		notices = append(notices, notice)
	}
	for _, session := range closedSessions {
		notice, err := s.stepClosedNoticeTx(tx, next, session)
		if err != nil {
			return protocol.StepReportResult{}, err
		}
		notices = append(notices, notice)
	}
	if err := tx.Commit(); err != nil {
		return protocol.StepReportResult{}, err
	}
	if defectAdded {
		s.deps.RefreshAfterAutoDefect()
	}
	// A failed accept, review or test step lowers the score of the worker's
	// task, and so does a defect agent-net recorded by itself.
	if defectAdded || s.deps.PickerStepCounts(e.Step, e.Result) {
		s.deps.RefreshPickerLogged()
	}
	for _, notice := range notices {
		if notice.ID != "" {
			s.logMessage(notice)
		}
	}
	view, err := s.ChangeView(next, p, false)
	return protocol.StepReportResult{Evidence: e, Change: view}, err
}

// reopenReporterTask lets the session that reported a step take it again, by
// queueing its task with that session's claim. It holds when the step's newest
// evidence came from session and either says needs_owner, or (for a report
// on commit, never merge) is on the same commit while no step that requires
// this one has passed: the newest evidence wins, as it does for every read, so
// the session can add a field it forgot or correct a result. Merge is never
// reopened this way: its pass moves the change. Another session's second
// report stays refused. A claim passes an empty commit.
func reopenReporterTask(tx *sql.Tx, c protocol.Change, p protocol.Pipeline, ref protocol.StepRef, commit, session string, now int64) error {
	var result, last, by string
	err := tx.QueryRow(`SELECT result,commit_hash,COALESCE(NULLIF(reported_by,''),by_session) FROM delivery_evidence
		WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=? ORDER BY seq DESC LIMIT 1`,
		c.ID, c.Revision, ref.Step, ref.For, boolInt(ref.AfterMerge)).Scan(&result, &last, &by)
	if errors.Is(err, sql.ErrNoRows) || by != session {
		return nil
	}
	if err != nil {
		return err
	}
	if result != string(protocol.StepResultNeedsOwner) {
		if commit == "" || ref.Step == protocol.StepMerge || last != commit {
			return nil
		}
		evidence, err := ChangeEvidence(tx, c.ID)
		if err != nil {
			return err
		}
		for _, s := range p.Steps {
			for _, r := range s.Requires {
				if r.StepRef != ref {
					continue
				}
				for _, old := range evidence {
					if old.Revision == c.Revision && old.StepRef == s.StepRef && old.Result == protocol.StepResultPass {
						return nil
					}
				}
			}
		}
	}
	return reopenStepTask(tx, c, p, ref, session, now)
}

// afterMergeDone reports whether every step after merge passed or is left
// out on merged change c.
func afterMergeDone(p protocol.Pipeline, c protocol.Change, evidence []protocol.Evidence) bool {
	for _, st := range p.Status(c, evidence) {
		if st.AfterMerge && st.State != protocol.StepStatePassed && st.State != protocol.StepStateSkipped {
			return false
		}
	}
	return true
}

// GetChange answers change.get: one change with its pipeline, revisions and
// evidence of every revision.
func (s *Store) GetChange(id string) (protocol.ChangeView, error) {
	c, ok, err := QueryChange(s.db, `id = ?`, id)
	if err != nil {
		return protocol.ChangeView{}, err
	}
	if !ok {
		return protocol.ChangeView{}, reject("unknown change %q", id)
	}
	p, err := s.Pipeline(c.Project)
	if err != nil {
		return protocol.ChangeView{}, err
	}
	return s.ChangeView(c, p, true)
}

// ListChanges answers change.list, newest change first.
func (s *Store) ListChanges(q protocol.ChangeListRequest) (protocol.ChangeListResult, error) {
	switch q.State {
	case "", protocol.ChangeListActive, protocol.ChangeListAny, protocol.ChangeOpen, protocol.ChangeMerged, protocol.ChangeDone, protocol.ChangeStopped:
	default:
		return protocol.ChangeListResult{}, reject("state must be active, open, merged, done, stopped or any, not %q", q.State)
	}
	if q.IfVersion != 0 && q.IfVersion == s.deps.ReadStamp() {
		return protocol.ChangeListResult{NotModified: true}, nil
	}
	q.IfVersion = 0
	if q.Limit <= 0 {
		q.Limit = changeListDefault
	} else if q.Limit > changeListMax {
		q.Limit = changeListMax
	}
	// Only common page sizes are kept, so distinct client limits cannot leave
	// an unbounded number of large pages in the shared read cache.
	if s.deps.ListCache != nil && (q.Limit == changeListDefault || q.Limit == changeListMax) {
		return s.deps.ListCache(q, func() (protocol.ChangeListResult, error) { return s.listChanges(q) })
	}
	return s.listChanges(q)
}

func (s *Store) listChanges(q protocol.ChangeListRequest) (protocol.ChangeListResult, error) {
	where, args := "1=1", []any{}
	switch q.State {
	case "", protocol.ChangeListActive:
		where += ` AND state IN ('open', 'merged')`
	case protocol.ChangeListAny:
	case protocol.ChangeOpen, protocol.ChangeMerged, protocol.ChangeDone, protocol.ChangeStopped:
		where += ` AND state = ?`
		args = append(args, q.State)
	default:
		return protocol.ChangeListResult{}, reject("state must be active, open, merged, done, stopped or any, not %q", q.State)
	}
	if q.Project != "" {
		where += ` AND project = ?`
		args = append(args, q.Project)
	}
	if q.Branch != "" {
		where += ` AND (branch = ? OR EXISTS (SELECT 1 FROM delivery_revisions r WHERE r.change_id=delivery_changes.id AND r.branch=?))`
		args = append(args, q.Branch, q.Branch)
	}
	if q.Caller != "" {
		where += ` AND caller = ?`
		args = append(args, q.Caller)
	}
	if q.After != "" {
		var seq int64
		err := s.db.QueryRow(`SELECT seq FROM delivery_changes WHERE id = ?`, q.After).Scan(&seq)
		if errors.Is(err, sql.ErrNoRows) {
			return protocol.ChangeListResult{}, reject("unknown change %q in after", q.After)
		}
		if err != nil {
			return protocol.ChangeListResult{}, err
		}
		where += ` AND seq < ?`
		args = append(args, seq)
	}
	limit := q.Limit
	if limit <= 0 {
		limit = changeListDefault
	}
	if limit > changeListMax {
		limit = changeListMax
	}
	rows, err := s.db.Query(`SELECT `+changeColumns+` FROM delivery_changes WHERE `+where+` ORDER BY seq DESC LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return protocol.ChangeListResult{}, err
	}
	var changes []protocol.Change
	for rows.Next() {
		c, err := ScanChange(rows)
		if err != nil {
			rows.Close()
			return protocol.ChangeListResult{}, err
		}
		changes = append(changes, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return protocol.ChangeListResult{}, err
	}
	out := protocol.ChangeListResult{Changes: []protocol.ChangeView{}, Branch: q.Branch}
	if len(changes) > limit {
		changes = changes[:limit]
		out.Next = changes[limit-1].ID
	}
	pipelines := map[string]protocol.Pipeline{}
	for _, c := range changes {
		if _, ok := pipelines[c.Project]; !ok {
			p, err := s.Pipeline(c.Project)
			if err != nil {
				return protocol.ChangeListResult{}, err
			}
			pipelines[c.Project] = p
		}
	}
	evidence, err := s.changeListEvidence(changes)
	if err != nil {
		return protocol.ChangeListResult{}, err
	}
	checks, err := s.changeListHandbackChecks(changes)
	if err != nil {
		return protocol.ChangeListResult{}, err
	}
	owners, err := s.changeListTaskOwners(changes)
	if err != nil {
		return protocol.ChangeListResult{}, err
	}
	callers, err := s.changeListCallers(changes, owners)
	if err != nil {
		return protocol.ChangeListResult{}, err
	}
	mergers, err := s.changeListMergerOnline(changes)
	if err != nil {
		return protocol.ChangeListResult{}, err
	}
	nodes, err := s.changeListNodeOnline(pipelines, owners)
	if err != nil {
		return protocol.ChangeListResult{}, err
	}
	data := &changeListData{evidence: evidence, checks: checks, owners: owners, callers: callers, mergers: mergers, nodes: nodes}
	for _, c := range changes {
		p := pipelines[c.Project]
		v, err := s.changeView(c, p, false, data)
		if err != nil {
			return protocol.ChangeListResult{}, err
		}
		if q.Lite {
			s.deps.LiteView(&v)
		}
		out.Changes = append(out.Changes, v)
	}
	if q.WantETag || q.IfETag != "" {
		out.ETag = s.deps.ETagOf(out)
		if out.ETag != "" && out.ETag == q.IfETag {
			return protocol.ChangeListResult{NotModified: true, ETag: out.ETag}, nil
		}
	}
	return out, nil
}

// ChangeView is change c with where its steps stand and the steps that may
// start now. full adds the pipeline, the revisions and all evidence.
func (s *Store) ChangeView(c protocol.Change, p protocol.Pipeline, full bool) (protocol.ChangeView, error) {
	return s.changeView(c, p, full, nil)
}

// stepKey names one step of one revision of a change.
type stepKey struct {
	id       string
	revision int
	ref      protocol.StepRef
}

type changeListData struct {
	evidence map[string][]protocol.Evidence
	checks   map[string]*protocol.HandbackCheck
	owners   map[string][]taskOwner
	callers  map[stepKey]callerAvailability
	mergers  map[string]bool
	nodes    map[string]bool
}

func (s *Store) changeView(c protocol.Change, p protocol.Pipeline, full bool, data *changeListData) (protocol.ChangeView, error) {
	var err error
	if data != nil {
		p = applyTaskOwners(p, data.owners[c.ID])
	} else {
		p, err = taskOwners(s.db, c, p)
		if err != nil {
			return protocol.ChangeView{}, err
		}
	}
	var evidence []protocol.Evidence
	if data != nil {
		evidence = data.evidence[c.ID]
	} else {
		evidence, err = ChangeEvidence(s.db, c.ID)
		if err != nil {
			return protocol.ChangeView{}, err
		}
	}
	v := protocol.ChangeView{Change: c, Steps: p.Status(c, evidence), Next: p.NextSteps(c, evidence)}
	var check *protocol.HandbackCheck
	if data != nil {
		check = data.checks[c.ID]
	} else {
		check, err = changeHandbackCheck(s.db, c.ID, c.Revision)
		if err != nil {
			return protocol.ChangeView{}, err
		}
	}
	v.HandbackCheck = check
	startedSteps := map[protocol.StepRef]bool{}
	for i := range v.Steps {
		st := &v.Steps[i]
		// Tasks queued under the previous rule remain ready across an upgrade. A
		// caller's test task handed out with its accept waits for the accept.
		if c.State == protocol.ChangeOpen && st.Step == protocol.StepTest && !st.AfterMerge && st.State == protocol.StepStateWaiting {
			var exists int
			if data != nil {
				if task, ok := findTaskOwner(data.owners[c.ID], st.StepRef); ok && task.owner != callerTaskOwner {
					exists = 1
				}
			} else {
				if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM delivery_step_tasks WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=0 AND owner_node<>?)`, c.ID, c.Revision, st.Step, st.For, callerTaskOwner).Scan(&exists); err != nil {
					return protocol.ChangeView{}, err
				}
			}
			if exists != 0 {
				st.State, st.Note = protocol.StepStateReady, ""
				v.Next = append(v.Next, st.StepRef)
			}
		}
		if st.State != protocol.StepStateReady {
			continue
		}
		if st.Owner.Kind == protocol.OwnerGitHub {
			st.State, st.Note = protocol.StepStateWaiting, "waiting for GitHub (integration not built)"
			startedSteps[st.StepRef] = true
			continue
		}
		if st.Owner.Kind == protocol.OwnerDelegate && st.Step == protocol.StepApprove {
			var claimed string
			if data != nil {
				claimed = findClaimedTask(data.owners[c.ID], st.StepRef)
				err = nil
			} else {
				err = s.db.QueryRow(`SELECT claimed_by FROM delivery_step_tasks WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=?`,
					c.ID, c.Revision, st.Step, st.For, boolInt(st.AfterMerge)).Scan(&claimed)
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return protocol.ChangeView{}, err
			}
			if claimed != "" {
				st.State = protocol.StepStateRunning
				st.Note = deliveryStatusNote(st.Note, "claimed by "+claimed)
				startedSteps[st.StepRef] = true
				continue
			}
			var online int
			if data != nil {
				task, _ := findTaskOwner(data.owners[c.ID], st.StepRef)
				if task.delegateInvalid {
					return protocol.ChangeView{}, errors.New("malformed JSON in delegates")
				}
				if task.delegateOnline {
					online = 1
				}
				err = nil
			} else {
				err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM delivery_step_tasks t, json_each(t.delegates) d JOIN sessions s ON s.online=1 AND s.worker=''
				WHERE t.change_id=? AND t.revision=? AND t.step=? AND t.for_step=? AND t.after_merge=?
				AND (d.value=`+sessionRepoSQL+` OR d.value='agent:'||COALESCE(s.agent_id,'')) AND s.harness NOT IN ('owner','bot','cto'))`,
					c.ID, c.Revision, st.Step, st.For, boolInt(st.AfterMerge)).Scan(&online)
			}
			if err != nil {
				return protocol.ChangeView{}, err
			}
			if online != 0 {
				st.Note = "waiting for a delegate or the owner"
				continue
			}
		}
		if st.Owner.Kind == protocol.OwnerPerson || (st.Owner.Kind == protocol.OwnerDelegate && st.Step == protocol.StepApprove) {
			st.State, st.Note = protocol.StepStateNeedsOwner, "waiting for owner approval"
			startedSteps[st.StepRef] = true
			continue
		}
		if st.Owner.Kind != protocol.OwnerNode && st.Owner.Kind != protocol.OwnerCaller && st.Owner.Kind != protocol.OwnerMerger {
			continue
		}
		var claimed string
		if data != nil {
			var found bool
			var task taskOwner
			task, found = findTaskOwner(data.owners[c.ID], st.StepRef)
			claimed = task.claimed
			err = nil
			if !found {
				err = sql.ErrNoRows
			}
		} else {
			err = s.db.QueryRow(`SELECT claimed_by FROM delivery_step_tasks
				WHERE change_id=? AND revision=? AND step=? AND for_step=? AND after_merge=?`,
				c.ID, c.Revision, st.Step, st.For, boolInt(st.AfterMerge)).Scan(&claimed)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return protocol.ChangeView{}, err
		}
		if errors.Is(err, sql.ErrNoRows) && st.Owner.Kind == protocol.OwnerCaller {
			continue
		}
		if st.Owner.Kind == protocol.OwnerMerger {
			var online int
			if data != nil {
				if data.mergers[c.Project] {
					online = 1
				}
			} else {
				if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM repos pm JOIN sessions s ON s.id=pm.merger_session WHERE pm.id=? AND s.online=1)`, c.Project).Scan(&online); err != nil {
					return protocol.ChangeView{}, err
				}
			}
			if online == 0 {
				st.State = protocol.StepStateWaiting
				st.Note = deliveryStatusNote(st.Note, "waiting for merger (offline)")
				startedSteps[st.StepRef] = true
				continue
			}
		}
		if claimed != "" {
			st.State = protocol.StepStateRunning
			st.Note = deliveryStatusNote(st.Note, "claimed by "+claimed)
			startedSteps[st.StepRef] = true
			continue
		}
		var online int
		var byParent, noLead bool
		if data != nil {
			switch st.Owner.Kind {
			case protocol.OwnerMerger:
				if data.mergers[c.Project] {
					online = 1
				}
			case protocol.OwnerCaller:
				available := data.callers[stepKey{c.ID, c.Revision, st.StepRef}]
				byParent, noLead = available.byParent, available.noLead
				if available.online {
					online = 1
				}
			case protocol.OwnerNode:
				if data.nodes[st.Owner.Node] {
					online = 1
				}
			}
			err = nil
		} else if st.Owner.Kind == protocol.OwnerMerger {
			err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM repos pm JOIN sessions s ON s.id=pm.merger_session WHERE pm.id=? AND s.online=1)`, c.Project).Scan(&online)
		} else if st.Owner.Kind == protocol.OwnerCaller {
			var holder CallerHolder
			if holder, err = ResolveCallerHolder(s.db, c.Caller, st.Step, s.deps.MergerLeads); err == nil {
				byParent = holder.ByParent
				noLead = holder.Session == ""
				err = s.db.QueryRow(`WITH holder(id) AS (VALUES(?)) SELECT `+CallerHolderLive+` FROM delivery_changes c, holder h WHERE c.id=?`, holder.Session, c.ID).Scan(&online)
			}
		} else {
			err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions s
				WHERE s.online=1 AND s.worker='' AND s.harness NOT IN ('owner','bot','cto')
				AND `+sessionRepoSQL+`=?)`, st.Owner.Node).Scan(&online)
		}
		if err != nil {
			return protocol.ChangeView{}, err
		}
		if online == 0 {
			owner := st.Owner.Node
			if st.Owner.Kind == protocol.OwnerMerger {
				owner = "merger"
			}
			if st.Owner.Kind == protocol.OwnerCaller {
				owner = "caller"
				if byParent {
					owner = "lead"
				}
			}
			waiting := "waiting for " + owner + " (offline)"
			if noLead {
				waiting = "the merger has no project lead"
			}
			st.Note = deliveryStatusNote(st.Note, waiting)
		}
	}
	if len(startedSteps) > 0 {
		next := v.Next[:0]
		for _, ref := range v.Next {
			if !startedSteps[ref] {
				next = append(next, ref)
			}
		}
		v.Next = next
	}
	if !full {
		// Keep the terminal observation even if its step was removed from
		// the current pipeline or configured to be skipped.
		for _, e := range evidence {
			if e.Fields["reconcile_kind"] != "" {
				v.Evidence = append(v.Evidence, e)
			}
		}
		return v, nil
	}
	v.Pipeline, v.Evidence = &p, evidence
	rows, err := s.db.Query(`SELECT change_id, number, branch, commit_hash, uncommitted, at FROM delivery_revisions WHERE change_id = ? ORDER BY number`, c.ID)
	if err != nil {
		return protocol.ChangeView{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var r protocol.Revision
		var uncommitted int
		if err := rows.Scan(&r.ChangeID, &r.Number, &r.Branch, &r.Commit, &uncommitted, &r.At); err != nil {
			return protocol.ChangeView{}, err
		}
		r.Uncommitted = uncommitted != 0
		v.Revisions = append(v.Revisions, r)
	}
	return v, rows.Err()
}

// ChangeDiffers reports whether a change made from another one differs in a
// stored field. Done is a slice, so the struct itself cannot be compared.
func ChangeDiffers(a, b protocol.Change) bool {
	if !slices.Equal(a.Done, b.Done) {
		return true
	}
	a.Done, b.Done = nil, nil
	return !reflect.DeepEqual(a, b)
}

func QueryChange(q Querier, where string, args ...any) (protocol.Change, bool, error) {
	c, err := ScanChange(q.QueryRow(`SELECT `+changeColumns+` FROM delivery_changes WHERE `+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return c, false, nil
	}
	return c, err == nil, err
}

func ScanChange(row interface{ Scan(...any) error }) (protocol.Change, error) {
	var c protocol.Change
	var origin, done string
	var uncommitted int
	if err := row.Scan(&c.ID, &c.Project, &c.Machine, &c.Branch, &c.TargetBranch, &c.BaseCommit, &c.HeadCommit, &uncommitted, &c.Revision,
		&origin, &c.Caller, &c.Title, &c.Difficulty, &c.State, &c.MergedCommit, &c.CreatedAt, &c.UpdatedAt, &c.Risk, &c.SensitivePath, &done); err != nil {
		return c, err
	}
	c.Uncommitted = uncommitted != 0
	if done != "" {
		if err := json.Unmarshal([]byte(done), &c.Done); err != nil {
			return c, err
		}
	}
	return c, json.Unmarshal([]byte(origin), &c.Origin)
}

// WriteChange inserts change c, or updates the stored row with its ID.
func WriteChange(tx *sql.Tx, c protocol.Change, insert bool) error {
	origin, err := json.Marshal(c.Origin)
	if err != nil {
		return err
	}
	done := "[]"
	if len(c.Done) > 0 {
		raw, err := json.Marshal(c.Done)
		if err != nil {
			return err
		}
		done = string(raw)
	}
	if insert {
		_, err = tx.Exec(`INSERT INTO delivery_changes(`+changeColumns+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			c.ID, c.Project, c.Machine, c.Branch, c.TargetBranch, c.BaseCommit, c.HeadCommit, boolInt(c.Uncommitted), c.Revision,
			string(origin), c.Caller, c.Title, c.Difficulty, c.State, c.MergedCommit, c.CreatedAt, c.UpdatedAt, c.Risk, c.SensitivePath, done)
		return err
	}
	_, err = tx.Exec(`UPDATE delivery_changes SET machine=?, branch=?, target_branch=?, base_commit=?, head_commit=?, uncommitted=?, revision=?,
		origin=?, title=?, difficulty=?, state=?, merged_commit=?, updated_at=?, risk=?, sensitive_path=?, done=? WHERE id=?`,
		c.Machine, c.Branch, c.TargetBranch, c.BaseCommit, c.HeadCommit, boolInt(c.Uncommitted), c.Revision,
		string(origin), c.Title, c.Difficulty, c.State, c.MergedCommit, c.UpdatedAt, c.Risk, c.SensitivePath, done, c.ID)
	return err
}

// setRevisionColumn stores the diff stat or the hand-back check of change c's
// current revision on its revision row. The row is written with
// the revision, so a missing one is a broken store, not something to skip.
func setRevisionColumn(tx *sql.Tx, c protocol.Change, column, value string) error {
	res, err := tx.Exec(`UPDATE delivery_revisions SET `+column+`=? WHERE change_id=? AND number=?`, value, c.ID, c.Revision)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("change %s has no revision %d row to store %s on", c.ID, c.Revision, column)
	}
	return nil
}

// insertRevision records change c's current head as its revision.
func insertRevision(tx *sql.Tx, c protocol.Change) error {
	at := c.UpdatedAt
	if at == 0 {
		at = c.CreatedAt
	}
	_, err := tx.Exec(`INSERT INTO delivery_revisions(change_id, number, branch, commit_hash, uncommitted, at) VALUES(?,?,?,?,?,?)`,
		c.ID, c.Revision, c.Branch, c.HeadCommit, boolInt(c.Uncommitted), at)
	return err
}

// insertTrainTipPostMergeTest gives each change in a batch the after-merge test from its one run.
func (s *Store) insertTrainTipPostMergeTest(tx *sql.Tx, c protocol.Change, p protocol.Pipeline, merge protocol.Evidence, now int64) error {
	merged := merge.Fields[protocol.FieldMergedCommit]
	st, ok := p.Find(protocol.StepRef{Step: protocol.StepTest, AfterMerge: true})
	if merged == "" || !ok || st.Owner.Kind == protocol.OwnerNone {
		return nil
	}
	// The current change's row is not written yet, so it joins as its own row.
	// A change with any after-merge test on its merged commit keeps it, pass or
	// fail, and only its current revision's runs can credit it: an older run
	// tested older code.
	rows, err := tx.Query(`WITH mc(id, project, revision, merged_commit) AS (
			SELECT id, project, revision, merged_commit FROM delivery_changes WHERE project=?
			UNION ALL SELECT ?, ?, ?, ?)
		SELECT mc.id FROM mc WHERE mc.merged_commit<>''
		AND NOT EXISTS (SELECT 1 FROM delivery_evidence x WHERE x.change_id=mc.id AND x.step=? AND x.after_merge=1 AND x.commit_hash=mc.merged_commit)
		AND EXISTS (SELECT 1 FROM delivery_evidence e WHERE e.change_id=mc.id AND e.revision=mc.revision AND e.step=? AND e.after_merge=0 AND e.result=?
			AND json_extract(e.fields,'$.suite')=?
			AND (COALESCE(NULLIF(json_extract(e.fields,'$.tested_commit'),''),e.commit_hash)=mc.merged_commit OR EXISTS (
				SELECT 1 FROM mc d JOIN delivery_evidence de ON de.change_id=d.id AND de.revision=d.revision
				WHERE d.project=mc.project AND d.merged_commit=COALESCE(NULLIF(json_extract(e.fields,'$.tested_commit'),''),e.commit_hash)
				AND de.step=? AND de.after_merge=0 AND de.result=? AND json_extract(de.fields,'$.suite')=?
				AND COALESCE(NULLIF(json_extract(de.fields,'$.tested_commit'),''),de.commit_hash)=d.merged_commit)))`,
		c.Project, c.ID, c.Project, c.Revision, merged,
		protocol.StepTest,
		protocol.StepTest, protocol.StepResultPass, protocol.SuiteFull,
		protocol.StepTest, protocol.StepResultPass, protocol.SuiteFull)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, id := range ids {
		ch, ok, err := QueryChange(tx, `id = ?`, id)
		if err != nil || !ok {
			return err
		}
		if id == c.ID {
			ch.MergedCommit = merged
		}
		evidence, err := ChangeEvidence(tx, id)
		if err != nil {
			return err
		}
		var test *protocol.Evidence
		for i := len(evidence) - 1; i >= 0; i-- {
			e := &evidence[i]
			if e.Revision == ch.Revision && e.Step == protocol.StepTest && !e.AfterMerge && e.Result == protocol.StepResultPass &&
				e.Fields[protocol.FieldSuite] == protocol.SuiteFull {
				test = e
				break
			}
		}
		if test == nil {
			continue
		}
		fields := map[string]string{protocol.FieldSuite: protocol.SuiteFull}
		for _, k := range []string{protocol.FieldRun, protocol.FieldIndependent} {
			if test.Fields[k] != "" {
				fields[k] = test.Fields[k]
			}
		}
		auto := protocol.Evidence{ChangeID: id, Revision: ch.Revision, StepRef: protocol.StepRef{Step: protocol.StepTest, AfterMerge: true}, Result: protocol.StepResultPass, Commit: ch.MergedCommit,
			Fields: fields, By: test.By, ReportedBy: test.ReportedBy, ByModel: test.ByModel, ByModelFamily: test.ByModelFamily,
			Note: "the merge queue's CI ran on the batch tip and this change is in the batch; the same run is the post-merge test", At: now}
		if err := auto.Validate(); err != nil {
			return err
		}
		if err := InsertEvidence(tx, auto); err != nil {
			return err
		}
		ch.State = protocol.ChangeMerged
		if err := s.QueueSteps(tx, ch, p, now); err != nil {
			return err
		}
		if err := retireStepMessages(tx, id); err != nil {
			return err
		}
	}
	return nil
}

func InsertEvidence(tx *sql.Tx, e protocol.Evidence) error {
	fields, err := json.Marshal(e.Fields)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO delivery_evidence(change_id, revision, step, for_step, after_merge, result, commit_hash, fields, by_session, reported_by, by_model, by_model_family, note, at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		e.ChangeID, e.Revision, e.Step, e.For, boolInt(e.AfterMerge), e.Result, e.Commit, string(fields), e.By, e.ReportedBy, e.ByModel, e.ByModelFamily, e.Note, e.At)
	return err
}

// changeHandbackCheck reads the pre-hand-back check stored with one revision.
// A revision recorded before checks existed has none.
func changeHandbackCheck(q Querier, id string, revision int) (*protocol.HandbackCheck, error) {
	var raw string
	err := q.QueryRow(`SELECT handback_check FROM delivery_revisions WHERE change_id=? AND number=?`, id, revision).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return parseHandbackCheck(raw)
}

func parseHandbackCheck(raw string) (*protocol.HandbackCheck, error) {
	if strings.TrimSpace(raw) == "" || raw == "null" {
		return nil, nil
	}
	var out protocol.HandbackCheck
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func changeListKeys(changes []protocol.Change) ([]byte, error) {
	type key struct {
		ID       string `json:"id"`
		Revision int    `json:"revision"`
	}
	keys := make([]key, len(changes))
	for i, c := range changes {
		keys[i] = key{c.ID, c.Revision}
	}
	return json.Marshal(keys)
}

func (s *Store) changeListHandbackChecks(changes []protocol.Change) (map[string]*protocol.HandbackCheck, error) {
	out := make(map[string]*protocol.HandbackCheck)
	if len(changes) == 0 {
		return out, nil
	}
	raw, err := changeListKeys(changes)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT r.change_id,r.handback_check FROM json_each(?) j
		JOIN delivery_revisions r ON r.change_id=json_extract(j.value,'$.id') AND r.number=json_extract(j.value,'$.revision')`, string(raw))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, data string
		if err := rows.Scan(&id, &data); err != nil {
			return nil, err
		}
		check, err := parseHandbackCheck(data)
		if err != nil {
			return nil, err
		}
		out[id] = check
	}
	return out, rows.Err()
}

// ChangeEvidence is every piece of evidence of change id, oldest first, so
// that among results with the same time the later report counts.
func ChangeEvidence(q Querier, id string) ([]protocol.Evidence, error) {
	rows, err := q.Query(`SELECT change_id, revision, step, for_step, after_merge, result, commit_hash, fields, by_session, reported_by, by_model, by_model_family, note, at
		FROM delivery_evidence WHERE change_id = ? ORDER BY seq`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []protocol.Evidence
	for rows.Next() {
		e, err := scanEvidence(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func scanEvidence(rows *sql.Rows) (protocol.Evidence, error) {
	var e protocol.Evidence
	var after int
	var fields string
	if err := rows.Scan(&e.ChangeID, &e.Revision, &e.Step, &e.For, &after, &e.Result, &e.Commit, &fields, &e.By, &e.ReportedBy, &e.ByModel, &e.ByModelFamily, &e.Note, &e.At); err != nil {
		return e, err
	}
	e.AfterMerge = after != 0
	if err := json.Unmarshal([]byte(fields), &e.Fields); err != nil {
		return e, err
	}
	if len(e.Fields) == 0 {
		e.Fields = nil
	}
	return e, nil
}

func (s *Store) changeListEvidence(changes []protocol.Change) (map[string][]protocol.Evidence, error) {
	out := make(map[string][]protocol.Evidence)
	if len(changes) == 0 {
		return out, nil
	}
	ids := make([]string, len(changes))
	for i, c := range changes {
		ids[i] = c.ID
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT change_id, revision, step, for_step, after_merge, result, commit_hash, fields, by_session, reported_by, by_model, by_model_family, note, at
		FROM delivery_evidence WHERE change_id IN (SELECT value FROM json_each(?)) ORDER BY seq`, string(raw))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		e, err := scanEvidence(rows)
		if err != nil {
			return nil, err
		}
		out[e.ChangeID] = append(out[e.ChangeID], e)
	}
	return out, rows.Err()
}

// checkMergeReady applies the same merge gate to reports and owner approvals.
func checkMergeReady(tx *sql.Tx, p protocol.Pipeline, c protocol.Change, e protocol.Evidence) error {
	if e.Step != protocol.StepMerge || e.Result != protocol.StepResultPass {
		return nil
	}
	evidence, err := ChangeEvidence(tx, c.ID)
	if err != nil {
		return err
	}
	if ready, missing := p.Ready(e.StepRef, c, evidence); !ready {
		return reject("merge is not ready: %s", strings.Join(missing, "; "))
	}
	return nil
}

// Keep the reason review is required when the gateway adds who it waits for.
func deliveryStatusNote(existing, status string) string {
	if strings.HasPrefix(existing, "required: ") {
		return existing + "; " + status
	}
	return status
}
