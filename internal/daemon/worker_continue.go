package daemon

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// checkWorkerWorktree refuses a missing checkout only when its branch is gone too.
func checkWorkerWorktree(r *workerRow) error {
	if r.Worktree == "" {
		return nil
	}
	info, err := os.Stat(r.Worktree)
	if os.IsNotExist(err) {
		if workerBranchExists(r) {
			return nil
		}
		return fmt.Errorf("worker %s worktree is gone: %s", r.SessionID, r.Worktree)
	}
	if err != nil {
		return fmt.Errorf("checking worker worktree: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("worker %s worktree is gone: %s is not a directory", r.SessionID, r.Worktree)
	}
	return nil
}

// workerBranchExists checks local refs only. It never fetches from a remote.
func workerBranchExists(r *workerRow) bool {
	if r.Branch == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := gitOut(ctx, first(r.MainPath, r.Path), "rev-parse", "--verify", "refs/heads/"+r.Branch+"^{commit}")
	return err == nil
}

// workerRetainedMap returns the set of worker IDs whose local worktree folder
// or local branch still exists, running at most one `git for-each-ref` per
// project directory. When reading a project's refs fails, its rows are kept as
// retained so cleanup fails safe.
func (d *Daemon) workerRetainedMap(ctx context.Context, rows []workerRow) map[string]bool {
	retained := make(map[string]bool)
	needBranch := make(map[string][]workerRow)
	for _, r := range rows {
		if r.Worktree == "" {
			continue
		}
		if info, err := os.Stat(r.Worktree); err == nil && info.IsDir() {
			retained[r.ID] = true
			continue
		}
		if r.Branch == "" {
			continue
		}
		project := first(r.MainPath, r.Path)
		if project == "" {
			continue
		}
		needBranch[project] = append(needBranch[project], r)
	}
	for project, projRows := range needBranch {
		if fi, err := os.Stat(project); err != nil || !fi.IsDir() {
			if err != nil && !os.IsNotExist(err) {
				for _, r := range projRows {
					retained[r.ID] = true
				}
			}
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		out, err := gitOutWithContext(rctx, project, "for-each-ref", "--format=%(refname)", "refs/heads/")
		cancel()
		if err != nil {
			for _, r := range projRows {
				retained[r.ID] = true
			}
			continue
		}
		branches := make(map[string]bool)
		for _, line := range strings.Split(out, "\n") {
			if line != "" {
				branches[line] = true
			}
		}
		for _, r := range projRows {
			if branches["refs/heads/"+r.Branch] {
				retained[r.ID] = true
			}
		}
	}
	return retained
}

// workerWorktreeRetained keeps a continuation while either local resource exists.
func workerWorktreeRetained(r *workerRow) bool {
	if r.Worktree == "" {
		return false
	}
	if info, err := os.Stat(r.Worktree); err == nil && info.IsDir() {
		return true
	}
	return workerBranchExists(r)
}

// continueBranch prepares the branch that a continued worker starts from. It
// saves the old worker's leftover changes, restores the old branch when cleanup
// removed it, checks that the old checkout or branch is still there, and
// reserves the branch for the start. It returns the reserved branch, or "" when
// there is none; the caller releases it.
//
// Cleanup takes resumeMu for each branch it removes, so the restore, the check
// and the reservation cannot interleave with a removal.
func (d *Daemon) continueBranch(ctx context.Context, path string, r *workerRow, old *worker, subject string, unfinished bool) (string, error) {
	d.resumeMu.Lock()
	defer d.resumeMu.Unlock()
	d.saveWorkerChanges(old, subject, r.EndedReason, unfinished)
	if err := restoreWorkerBranch(ctx, path, r); err != nil {
		return "", err
	}
	if err := checkWorkerWorktree(r); err != nil {
		return "", err
	}
	if r.Branch == "" {
		return "", nil
	}
	if _, err := gitOut(ctx, path, "rev-parse", "--verify", "refs/heads/"+r.Branch+"^{commit}"); err != nil {
		return "", nil
	}
	d.reserveWorkerBase(r.Branch)
	return r.Branch, nil
}

// restoreWorkerBranch makes the old worker's branch again when cleanup removed
// it. Cleanup removes an unchanged worker branch, even when its starting commit
// contains work inherited from an earlier worker. Restore it when another worker
// branch points there, or its commit is outside main HEAD. This also works if
// main has since incorporated that work.
func restoreWorkerBranch(ctx context.Context, path string, r *workerRow) error {
	if r.Branch == "" || r.Base == "" {
		return nil
	}
	if _, err := gitOut(ctx, path, "rev-parse", "--verify", "refs/heads/"+r.Branch+"^{commit}"); err == nil {
		return nil
	}
	parents, err := gitOut(ctx, path, "for-each-ref", "--format=%(refname)", "--points-at", r.Base, "refs/heads/agent-net/")
	if err != nil {
		return fmt.Errorf("cannot find worker branches at %s: %w", r.Base, err)
	}
	_, ancestorErr := gitOut(ctx, path, "merge-base", "--is-ancestor", r.Base, "HEAD")
	if parents == "" && ancestorErr == nil {
		return nil
	}
	if _, err := gitOut(ctx, path, "branch", r.Branch, r.Base); err != nil {
		return fmt.Errorf("cannot restore worker branch %s: %w", r.Branch, err)
	}
	return nil
}

// continueEndWait is how long a continue waits for a worker that has sent its
// hand-back notice to finish ending before it is refused.
const continueEndWait = 10 * time.Second

// awaitWorkerEnd waits until a worker that handed back has left the running
// set, and returns the record as the end left it. endWorker saves the record
// before it unregisters the worker, so a record read after the wait has its
// ended reason.
func (d *Daemon) awaitWorkerEnd(ctx context.Context, id, session string) (*workerRow, error) {
	deadline := time.Now().Add(continueEndWait)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		d.wmu.Lock()
		w := d.workers[id]
		handingBack := w != nil && w.handingBack
		d.wmu.Unlock()
		if !handingBack {
			break
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("worker %s is still running: wait for it to end, or stop it first", session)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
	rows, err := d.st.workers()
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if rows[i].ID == id {
			return &rows[i], nil
		}
	}
	return nil, fmt.Errorf("this machine has no record of worker %s any more", session)
}

// continueBody is what a continue adds after the continue line, and what the
// new worker's record keeps. A brief with a done list makes a new round: one
// current done list, older ones as history. Anything else keeps the old first
// task with the caller's free text added.
func continueBody(r *workerRow, added string, brief *protocol.WorkerBrief) string {
	if brief != nil && len(brief.DoneLines()) > 0 {
		return continueRound(r.TaskFull, *brief)
	}
	if added != "" {
		return r.TaskFull + "\n\nAlso: " + added
	}
	return r.TaskFull
}

// continueTaskText is the text the judge reads for a continue: the continue
// line and the body. The start puts the state block before it.
func (d *Daemon) continueTaskText(r *workerRow, where, added string, brief *protocol.WorkerBrief) string {
	return protocol.ContinueIntroWithSettings(r.EndedReason, where, d.SettingsSnapshot(), r.Project) + "\n\n" + continueBody(r, added, brief)
}

// continueWhere is the place a continued worker starts: the old worker's
// folder, or its branch. It is what the continue line says, and what
// continueWorker sets when the branch is there.
func continueWhere(r *workerRow) string {
	if r.Worktree == "" {
		return "folder"
	}
	if r.Branch != "" {
		return "branch"
	}
	return ""
}

// continueRecord finds this machine's record of the worker a continue names,
// and checks that the requester may continue it: the session that started it,
// or the session that replaced that one, or a live session of its Agent while
// the caller is gone (decision 0250). The gateway judges the last two, since
// this record can predate a replace on another machine.
func (d *Daemon) continueRecord(ctx context.Context, session, requester string) (*workerRow, error) {
	rows, err := d.st.workers()
	if err != nil {
		return nil, err
	}
	var r *workerRow
	for i := range rows {
		if rows[i].SessionID == session {
			r = &rows[i]
		}
	}
	if r == nil {
		if d.st.noRestart(session) == noRestartExpired {
			return nil, fmt.Errorf("%s", noRestartReason(session, noRestartExpired))
		}
		return nil, fmt.Errorf("this machine has no record of worker %s any more", session)
	}
	if r.Owner != requester && !d.workerCallerStands(ctx, session, requester) {
		return nil, fmt.Errorf("worker %s ended, and only the session that started it, or a live session of its agent, can continue it", session)
	}
	return r, nil
}

// judgeContinueBrief handles "worker.continue_judge": the judge's result for
// the brief a continue runs when the caller adds work to it. The gateway picks
// the model at that level and D before it starts the worker, and the start
// records the same result instead of judging the changed brief again.
func (d *Daemon) judgeContinueBrief(ctx context.Context, p protocol.WorkerContinueJudge) (protocol.WorkerContinueBrief, error) {
	var none protocol.WorkerContinueBrief
	if p.Session == "" || p.Task == "" {
		return none, fmt.Errorf("a continue judge needs the old worker and the work the caller adds")
	}
	r, err := d.continueRecord(ctx, p.Session, p.Requester)
	if err != nil {
		return none, err
	}
	d.wmu.Lock()
	running := d.workers[r.ID] != nil
	d.wmu.Unlock()
	if running || r.EndedReason == "" {
		return none, fmt.Errorf("worker %s is still running: wait for it to end, or stop it first", p.Session)
	}
	if r.TaskFull == "" {
		return none, fmt.Errorf("the record of worker %s has no task (it was made by an older agent-net)", p.Session)
	}
	path := first(r.MainPath, r.Path)
	return protocol.WorkerContinueBrief{Assessment: d.assessWorkerStart(ctx, path, d.continueTaskText(r, continueWhere(r), p.Task, p.Brief))}, nil
}

// continueWorker handles "worker.continue" from the gateway: it starts a new
// worker from an ended one of this machine. The new worker has the same
// project, harness and model unless the caller says otherwise, a new worktree
// on a new branch made from the old worker's branch, and the old worker's full
// first task. Only the owner named in the old worker's record may ask.
func (d *Daemon) continueWorker(ctx context.Context, p protocol.WorkerContinue) (protocol.WorkerContinued, error) {
	var none protocol.WorkerContinued
	r, err := d.continueRecord(ctx, p.Session, p.Requester)
	if err != nil {
		return none, err
	}
	// A hand-back sends its notice to the owner before the worker is ended, and
	// the notice says that a message from the owner starts the worker again. A
	// continue that arrives with the notice waits for the end, and for its
	// worktree and branch to be settled, instead of being refused. A worker
	// that is still working is refused at once.
	d.wmu.Lock()
	w := d.workers[r.ID]
	running, handingBack := w != nil, w != nil && w.handingBack
	d.wmu.Unlock()
	if handingBack || (r.EndedReason == "" && !running) {
		ended, err := d.awaitWorkerEnd(ctx, r.ID, p.Session)
		if err != nil {
			return none, err
		}
		r = ended
	}
	// The claim keeps a message restart of the old worker out until the new
	// worker has started; then the old one is marked continued for good.
	release, err := d.claimRelaunch(r.ID, p.Session, noRestartContinued)
	if err != nil {
		return none, err
	}
	defer release()
	d.wmu.Lock()
	running = d.workers[r.ID] != nil
	d.wmu.Unlock()
	if running || r.EndedReason == "" {
		return none, fmt.Errorf("worker %s is still running: wait for it to end, or stop it first", p.Session)
	}
	if r.TaskFull == "" {
		return none, fmt.Errorf("the record of worker %s has no task (it was made by an older agent-net)", p.Session)
	}
	path := first(r.MainPath, r.Path)
	harness, model := r.Harness, r.Model
	if p.Harness != "" && p.Harness != r.Harness {
		harness, model = p.Harness, ""
	}
	if p.Model != "" {
		model = p.Model
	}
	// The new worker belongs to the session that continues it: the old caller,
	// or the session that stood for it (decision 0250).
	owner, ownerName := r.Owner, r.OwnerName
	if p.Requester != r.Owner {
		owner, ownerName = p.Requester, ""
		if view, err := d.agentView(ctx, p.Requester); err == nil {
			ownerName = view.Profile.Name
		}
	}
	l := protocol.WorkerLaunch{StartRef: p.StartRef, Project: r.Project, Path: path, Harness: harness, Model: model, Owner: owner, OwnerName: ownerName,
		Title:       first(p.Title, r.Title),
		Permissions: r.Permissions, FromCTO: p.FromCTO, // the old worker's level, not the project's current one
		DifficultyAsked: r.DifficultyAsked, DifficultyUsed: r.DifficultyUsed, Touches: splitTouches(r.Touches),
		TaskID: first(p.TaskID, first(r.TaskID, r.SessionID)), ContinuationPartial: r.DoneStatus != "" && r.DonePartial,
		// The new branch carries the same delivery change.
		ChangeID: r.ChangeID}
	if len(p.Touches) > 0 {
		l.Touches = p.Touches
	}
	where := ""
	switch {
	case r.Worktree == "":
		l.Isolation = protocol.IsolationNone
		where = "folder"
	default:
		l.Isolation = protocol.IsolationWorktree
		// Leftover changes (a partial hand-back, or an end with
		// delivery.save_unfinished off) are committed on the old branch now,
		// whatever that setting says, so the new branch has them. Complete
		// work gets the title as its subject, other work the unfinished
		// subject. When everything is committed already this does nothing.
		subject := unfinishedSubject(r.ID, r.EndedReason)
		title := strings.TrimSpace(strings.SplitN(r.Title, "\n", 2)[0])
		complete := title != "" && r.DoneStatus == protocol.StatusDone && !r.DonePartial
		if complete {
			subject = title
		}
		old := &worker{id: r.ID, worktree: r.Worktree, branch: r.Branch, harness: r.Harness, model: r.Model, sessionID: r.SessionID,
			owner: r.Owner, ownerName: r.OwnerName, difficultyAsked: r.DifficultyAsked, difficultyUsed: r.DifficultyUsed}
		// A complete hand-back recorded a head. Leftover untracked files stay
		// in the worktree, so the continue does not move that branch past it.
		old.keepUntracked = r.DoneStatus == protocol.StatusDone && !r.DonePartial
		base, err := d.continueBranch(ctx, path, r, old, subject, !complete)
		if err != nil {
			return none, err
		}
		// The start holds the branch until it has its worktree, so cleanup
		// cannot remove it while the judge runs or the start waits in the queue.
		defer d.releaseWorkerBase(base)
		if base != "" {
			l.Base = base
			where = "branch"
		}
	}
	// The state is read after the leftovers are committed, so it is what the
	// new worker finds.
	dir, ref := continueStateDir(r, where)
	record := continueBody(r, p.Task, p.Brief)
	task := continueStateBlock(ctx, dir, ref) + "\n\n" + d.continueTaskText(r, where, p.Task, p.Brief)
	l.Task, l.RecordTask = task, record
	// A continue keeps the judge label of the run it continues, unless the
	// caller adds work to the brief. Then the new brief is assessed once
	// before the start: the gateway asks this machine for it before it picks,
	// and the same result is recorded here. A machine that answers an older
	// gateway assesses the changed brief now.
	if p.Assessment != nil && (p.Task == "" || p.TaskJudged) {
		kept := *p.Assessment
		kept.RunID = protocol.NewID("k")
		kept.SessionID = ""
		kept.StartedAt = time.Now().UnixNano()
		kept.AssessedAt = time.Now().Unix()
		kept.PickerLabel = protocol.WorkerLevel(&kept)
		l.Assessment = &kept
	} else {
		l.Assessment = d.assessWorkerStart(ctx, path, task)
	}
	l.DifficultyAsked, l.DifficultyUsed = protocol.WorkerLevel(l.Assessment), protocol.WorkerLevel(l.Assessment)
	out, err := d.startWorker(ctx, l)
	if err != nil {
		return none, err
	}
	if out.NoRoom {
		return protocol.WorkerContinued{WorkerLaunched: out}, nil
	}
	// The continued worker shares the record line of the worker it continues, so
	// a pending record retry of the old head stops once the new head records.
	d.shareRecordLine(r.ID, out.WorkerID)
	if err := d.st.markNoRestart(r.SessionID, noRestartContinued); err != nil {
		d.Logf("worker %s: mark continued: %v", r.ID, err)
	}
	out.Task = task
	return protocol.WorkerContinued{WorkerLaunched: out, Project: r.Project, Path: path, Harness: harness, Model: model, Title: l.Title, Assessment: l.Assessment}, nil
}
