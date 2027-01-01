package daemon

// The daemon side of the delivery tools agent_change_submit, agent_step_report
// and agent_changes_find (decision 0057, docs/design/delivery-pipeline.md).
// The daemon fills in what only it can know: the calling session, its project,
// the branch head from git and whether the work is committed, and the model.
// It checks that done_by is a worker the caller started, then sends the
// gateway frames. The caller is never taken from the arguments. A worker's
// complete hand-back submits its change too (origin worker): see
// recordHandbackChange.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/redact"
)

// dispatchDelivery serves the delivery tool methods. handled is false for
// other methods.
func (lc *localConn) dispatchDelivery(ctx context.Context, client, method string, raw json.RawMessage) (res any, handled bool, err error) {
	switch method {
	case protocol.OpChangeSubmit, protocol.OpStepClaim, protocol.OpStepReport, protocol.OpChangesFind, protocol.OpFrictionMarkLead, protocol.OpFrictionReport:
	default:
		return nil, false, nil
	}
	sid, ls, err := lc.callerSession(client, method)
	if err != nil {
		return nil, true, err
	}
	if ls == nil {
		return nil, true, fmt.Errorf("%s needs an agent session", method)
	}
	d := lc.d
	d.mu.Lock()
	info := ls.info
	d.mu.Unlock()
	switch method {
	case protocol.OpChangeSubmit:
		if info.Worker != nil {
			return nil, true, errors.New("a worker does not submit changes: its complete hand-back does")
		}
		var a protocol.ChangeSubmitArgs
		if err := decodeDeliveryArgs(method, raw, &a); err != nil {
			return nil, true, err
		}
		res, err := d.changeSubmit(ctx, sid, info, a)
		return res, true, err
	case protocol.OpStepClaim:
		if info.Worker != nil {
			return nil, true, errors.New("a worker does not claim delivery steps")
		}
		var a protocol.StepClaimArgs
		if err := decodeDeliveryArgs(method, raw, &a); err != nil {
			return nil, true, err
		}
		q := protocol.StepClaimRequest{SessionID: sid, ChangeID: a.Change, StepRef: a.StepRef, Commit: a.Commit, Reviewer: a.Reviewer}
		if err := q.Validate(); err != nil {
			return nil, true, err
		}
		var out protocol.StepClaimResult
		err := d.deliveryCall(ctx, protocol.FrameStepClaim, q, &out)
		return out, true, err
	case protocol.OpFrictionMarkLead:
		if info.Worker != nil {
			return nil, true, errors.New("a worker does not set the status of friction reports")
		}
		var a protocol.FrictionMarkRequest
		if err := decodeDeliveryArgs(method, raw, &a); err != nil {
			return nil, true, err
		}
		if err := a.Validate(); err != nil {
			return nil, true, err
		}
		// The gateway checks that this session is a lead; the session is also the actor.
		var out protocol.FrictionMarkResult
		err := d.deliveryCall(ctx, protocol.FrameFrictionMark, protocol.FrictionMarkCall{Actor: sid, SessionID: sid, FrictionMarkRequest: a}, &out)
		return out, true, err
	case protocol.OpFrictionReport:
		var a protocol.FrictionReportArgs
		if err := decodeDeliveryArgs(method, raw, &a); err != nil {
			return nil, true, err
		}
		if err := a.Validate(); err != nil {
			return nil, true, err
		}
		project := strings.TrimSpace(a.Project)
		if project == "" {
			project = info.Repo.Project
		}
		q := protocol.FrictionReportRequest{SessionID: sid, Project: project, ChangeID: strings.TrimSpace(a.Change),
			Harness: info.Harness, Model: info.Model, Entries: a.Friction}
		var out protocol.FrictionReportResult
		err := d.deliveryCall(ctx, protocol.FrameFrictionReport, q, &out)
		return out, true, err
	case protocol.OpStepReport:
		if info.Worker != nil {
			return nil, true, errors.New("a worker does not report delivery steps: its caller reports, with done_by naming the worker")
		}
		var a protocol.StepReportArgs
		if err := decodeDeliveryArgs(method, raw, &a); err != nil {
			return nil, true, err
		}
		res, err := d.stepReportReply(ctx, sid, info, a)
		return res, true, err
	default:
		var a protocol.ChangesFindArgs
		if err := decodeDeliveryArgs(method, raw, &a); err != nil {
			return nil, true, err
		}
		res, err := d.changesFind(ctx, sid, a)
		return res, true, err
	}
}

func decodeDeliveryArgs(method string, raw json.RawMessage, v any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("bad %s params; use the tool's input schema: %v", method, err)
	}
	return nil
}

// deliveryCall sends one delivery frame to the gateway.
func (d *Daemon) deliveryCall(ctx context.Context, typ string, params, out any) error {
	raw, err := d.call(ctx, typ, params)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("bad %s answer from the gateway: %v", typ, err)
	}
	return nil
}

// deliveryContextProject asks the gateway for the session's resolved repo.
// Older gateways answer policy.get using the legacy project string.
func (d *Daemon) deliveryContextProject(ctx context.Context, sid string) (string, error) {
	raw, err := d.call(ctx, "policy.get", protocol.PolicyGet{SessionID: sid})
	if err != nil {
		return "", err
	}
	var got protocol.PolicyGot
	if err := json.Unmarshal(raw, &got); err != nil {
		return "", err
	}
	return got.Project, nil
}

// changeSubmit builds change.submit from the caller's session and git.
func (d *Daemon) changeSubmit(ctx context.Context, sid string, info protocol.SessionInfo, a protocol.ChangeSubmitArgs) (protocol.ChangeSubmitResult, error) {
	var out protocol.ChangeSubmitResult
	folder := info.Repo.Worktree
	if folder == "" {
		folder = info.Cwd
	}
	if info.Repo.Root == "" || !isGitRepo(ctx, folder) {
		return out, fmt.Errorf("your session folder %s is not in a git repository with a commit: submit from a session in the change's repository", folder)
	}
	project, err := d.deliveryContextProject(ctx, sid)
	if err != nil {
		return out, fmt.Errorf("cannot resolve session's repo context: %w", err)
	}
	if project != info.Repo.Project {
		return out, fmt.Errorf("session's repo context %q does not match its folder's project %q", project, info.Repo.Project)
	}
	if a.Change != "" {
		var view protocol.ChangeView
		if err := d.deliveryCall(ctx, protocol.FrameChangeGet, protocol.ChangeGetRequest{ChangeID: a.Change}, &view); err == nil && view.Change.Project != "" && view.Change.Project != project && view.Change.Caller == sid {
			if a.Project != "" && a.Project != view.Change.Project {
				return out, fmt.Errorf("change %s is for project %s, not %s", a.Change, view.Change.Project, a.Project)
			}
			if folder, err = d.projectFolderHere(ctx, view.Change.Project); err != nil {
				return out, err
			}
			project = view.Change.Project
		}
	} else if a.Project != "" && a.Project != project {
		// The first change of a branch that a worker this session started made in
		// another project on this machine. The session may submit it because the
		// worker is its own; the branch names the work.
		started, err := d.startedWorkerBranch(ctx, sid, a.Project, a.Branch)
		if err != nil {
			return out, err
		}
		if started {
			if folder, err = d.projectFolderHere(ctx, a.Project); err != nil {
				return out, err
			}
			project = a.Project
		}
	}
	if a.Project != "" && a.Project != project {
		return out, fmt.Errorf("project %q is not your session's project %q: submit from a session in %q", a.Project, project, a.Project)
	}
	branch := a.Branch
	if branch == "" {
		current, err := gitOut(ctx, folder, "rev-parse", "--abbrev-ref", "HEAD")
		if err != nil || current == "" || current == "HEAD" {
			return out, fmt.Errorf("your session folder %s is not on a branch: give branch", folder)
		}
		branch = current
	}
	head, err := gitBranchHead(ctx, folder, branch)
	if err != nil {
		return out, err
	}
	commit := head
	if a.Commit != "" {
		if !protocol.ValidCommit(a.Commit) {
			return out, errors.New("commit must be the full hash of the branch head (40 or 64 hexadecimal characters)")
		}
		if _, err := gitOut(ctx, folder, "cat-file", "-e", a.Commit+"^{commit}"); err != nil {
			return out, fmt.Errorf("commit %s is not in the repository at %s", a.Commit, folder)
		}
		if a.Commit != head {
			if _, err := gitOut(ctx, folder, "merge-base", "--is-ancestor", a.Commit, head); err != nil {
				return out, fmt.Errorf("commit %s is not on branch %q (its head is %s)", a.Commit, branch, head)
			}
		}
		commit = a.Commit
	}
	// Changes that are not committed belong to the head, not to an older
	// commit.
	uncommitted := false
	if commit == head {
		if uncommitted, err = branchUncommitted(ctx, folder, branch); err != nil {
			return out, err
		}
	}
	q := protocol.ChangeSubmitRequest{SessionID: sid, ChangeID: a.Change, Project: project, Branch: branch, TargetBranch: a.TargetBranch,
		HeadCommit: commit, Uncommitted: uncommitted, Title: a.Title, Fixes: a.Fixes, FixesSeverity: a.FixesSeverity,
		Origin: protocol.ChangeOrigin{Kind: protocol.OriginSession, SessionID: sid, Model: info.Model, ModelFamily: protocol.ModelFamily(info.Harness, info.Model)}}
	if err := q.Validate(); err != nil {
		return out, err
	}
	if q.TargetBranch != "" {
		if target, err := gitBranchHead(ctx, folder, q.TargetBranch); err == nil {
			if base, err := gitOut(ctx, folder, "merge-base", target, commit); err == nil && protocol.ValidCommit(base) {
				q.BaseCommit = base
				if q.TargetBranch == cleanupDefaultBranch(ctx, folder, "") {
					// The local default branch can be behind its remote, and
					// its merge-base would count the remote's newer commits.
					q.BaseCommit = handbackDiffBase(ctx, folder, base, commit)
				}
			}
		}
	}
	// A continuation already knows the commit its work started from. Use it
	// when the submit names no target branch, so the diff stat is computed
	// instead of "diff unavailable". The stored base is kept only when it
	// still holds the new head, and the diff is measured from the merge-base
	// with the default branch now.
	if q.BaseCommit == "" && a.Change != "" {
		var view protocol.ChangeView
		if err := d.deliveryCall(ctx, protocol.FrameChangeGet, protocol.ChangeGetRequest{ChangeID: a.Change}, &view); err == nil && view.Change.Project == q.Project {
			if base := view.Change.BaseCommit; protocol.ValidCommit(base) {
				if _, err := gitOut(ctx, folder, "merge-base", "--is-ancestor", base, commit); err == nil {
					q.BaseCommit = handbackDiffBase(ctx, folder, base, commit)
				}
			}
		}
	}
	// The diff stat is measured from the base the change holds. When there is
	// none that still holds the head (no target branch, a rebased branch, or
	// a base this folder does not have), it is measured from the merge-base
	// with the default branch, as a worker's hand-back is. The change's base
	// commit is not changed here: the gateway reads it to tell whether a head
	// has work beyond its base.
	statBase := q.BaseCommit
	if statBase == "" {
		statBase = defaultMergeBase(ctx, folder, commit)
	}
	if protocol.ValidCommit(statBase) {
		if stat, err := gitOut(ctx, folder, "diff", "--stat", statBase, commit); err == nil {
			q.DiffStat = deliveryDiffStat(stat)
		}
	}
	if err := d.deliveryCall(ctx, protocol.FrameChangeSubmit, q, &out); err != nil {
		return out, err
	}
	out.Change = fillChangeView(out.Change)
	return out, nil
}

// projectFolderHere is the folder this machine registered for project. It must
// be a git repository with a commit. A project registered only on other
// machines names them in the error.
func (d *Daemon) projectFolderHere(ctx context.Context, project string) (string, error) {
	var projects protocol.ProjectsResult
	raw, err := d.call(ctx, "query.projects", protocol.QueryProjects{})
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(raw, &projects); err != nil {
		return "", err
	}
	var machines []string
	var local string
	for _, p := range projects.Projects {
		if p.Name != project || (p.Source != protocol.SourceRegistered && p.Source != protocol.SourceBoth) {
			continue
		}
		if p.NodeID == d.cfg.NodeID {
			if local != "" && local != p.Path {
				return "", fmt.Errorf("project %q has multiple registered folders on this machine", p.Name)
			}
			local = p.Path
		} else if p.Hostname != "" {
			machines = append(machines, p.Hostname)
		} else {
			machines = append(machines, p.NodeID)
		}
	}
	if local == "" {
		return "", fmt.Errorf("project %q is not registered on this machine; registered machines: %s", project, strings.Join(machines, ", "))
	}
	if !isGitRepo(ctx, local) {
		return "", fmt.Errorf("registered project folder %s is not a git repository with a commit", local)
	}
	return local, nil
}

// startedWorkerBranch reports whether branch is a branch of a worker that
// session started in project: the branch the worker began on, or the branch its
// worktree moved to with commits beyond its base, which is the branch its
// hand-back delivers.
func (d *Daemon) startedWorkerBranch(ctx context.Context, session, project, branch string) (bool, error) {
	if branch == "" {
		return false, nil
	}
	workers, err := d.st.workerBranchesOf(session, project)
	if err != nil {
		return false, err
	}
	for _, w := range workers {
		if w.Branch == branch {
			return true, nil
		}
		if w.Worktree != "" && protocol.ValidCommit(w.Base) && handbackBranch(ctx, w.Worktree, w.Branch, w.Base) == branch {
			return true, nil
		}
	}
	return false, nil
}

// gitBranchHead is the full hash of the head of a local branch.
func gitBranchHead(ctx context.Context, dir, branch string) (string, error) {
	head, err := gitOut(ctx, dir, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch+"^{commit}")
	if err != nil || !protocol.ValidCommit(head) {
		return "", fmt.Errorf("branch %q is not a local branch of the repository at %s", branch, dir)
	}
	return head, nil
}

// handbackBranch is the branch a complete hand-back delivers. When the worker
// moved its worktree to another local branch and that branch has commits
// beyond the base, it is that branch: the one its work is on, pushed or not.
// A detached HEAD, a branch with no commits beyond the base, or no base keeps
// the start branch.
func handbackBranch(ctx context.Context, dir, start, base string) string {
	if !protocol.ValidCommit(base) {
		return start
	}
	ref, err := gitOut(ctx, dir, "symbolic-ref", "-q", "HEAD")
	if err != nil {
		return start
	}
	current, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok || current == "" || current == start {
		return start
	}
	beyond, err := gitOut(ctx, dir, "rev-list", "--count", base+"..HEAD")
	if err != nil || beyond == "0" {
		return start
	}
	return current
}

// deliveredBranch is the branch a hand-back recorded when it is not the start
// branch, and "" otherwise.
func (d *Daemon) deliveredBranch(ctx context.Context, w *worker) string {
	d.wmu.Lock()
	dir, start, base := w.worktree, w.branch, w.base
	d.wmu.Unlock()
	if dir == "" || start == "" {
		return ""
	}
	if b := handbackBranch(ctx, dir, start, base); b != start {
		return b
	}
	return ""
}

// branchUncommitted reports whether the worktree that has branch checked out
// has changes that are not committed, untracked files included. Files a
// harness made for itself do not count (notWorkerWork). A branch that no
// worktree has checked out has none.
func branchUncommitted(ctx context.Context, dir, branch string) (bool, error) {
	list, err := gitOut(ctx, dir, "worktree", "list", "--porcelain")
	if err != nil {
		return false, err
	}
	path := ""
	for _, line := range strings.Split(list, "\n") {
		if p, ok := strings.CutPrefix(line, "worktree "); ok {
			path = p
		} else if line == "branch refs/heads/"+branch && path != "" {
			return hasWorkLeftovers(ctx, path)
		}
	}
	return false, nil
}

// stepReportReply answers agent_step_report: one short result, or one for each
// report of a batch. The full change is not sent back: its hand-back check
// output and done list made one reply over 10 KB, and a reporter that needs
// the change reads it with agent_changes_find. A refused report of a batch
// carries its error and the rest still run, so one bad report does not hold
// back the others.
func (d *Daemon) stepReportReply(ctx context.Context, sid string, info protocol.SessionInfo, a protocol.StepReportArgs) (protocol.StepReportReply, error) {
	var out protocol.StepReportReply
	batch, err := a.IsBatch()
	if err != nil {
		return out, err
	}
	if !batch {
		res, err := d.stepReport(ctx, sid, info, a)
		if err != nil {
			return out, err
		}
		out.StepReportShort = protocol.ShortStepReport(res)
		return out, nil
	}
	out.Reports = make([]protocol.StepReportShort, 0, len(a.Reports))
	for _, item := range a.Reports {
		res, err := d.stepReport(ctx, sid, info, item.Single())
		if err != nil {
			out.Reports = append(out.Reports, protocol.StepReportShort{Change: item.Change, Step: item.StepRef.String(), Error: err.Error()})
			continue
		}
		out.Reports = append(out.Reports, protocol.ShortStepReport(res))
	}
	return out, nil
}

// stepReport sends step.report for the calling session, after checking that
// done_by is a worker it started.
func (d *Daemon) stepReport(ctx context.Context, sid string, info protocol.SessionInfo, a protocol.StepReportArgs) (protocol.StepReportResult, error) {
	var out protocol.StepReportResult
	doneBy := a.DoneBy
	if doneBy == sid {
		doneBy = ""
	}
	q := protocol.StepReportRequest{SessionID: sid, ChangeID: a.Change, StepRef: a.StepRef, Result: a.Result, Commit: a.Commit,
		Fields: a.Fields, DoneBy: doneBy, Note: a.Note, Until: a.Until, Friction: a.Friction}
	if err := q.Validate(); err != nil {
		return out, err
	}
	if doneBy == protocol.EvidenceByOwner {
		return out, errors.New("done_by owner is not allowed from a session")
	} else if doneBy != "" {
		if err := d.checkStartedWorker(ctx, sid, doneBy); err != nil {
			return out, err
		}
	}
	if q.Step == protocol.StepMerge && q.Result == protocol.StepResultPass && q.Fields[protocol.FieldMergedCommit] != "" {
		var view protocol.ChangeView
		if err := d.deliveryCall(ctx, protocol.FrameChangeGet, protocol.ChangeGetRequest{ChangeID: q.ChangeID}, &view); err != nil {
			return out, err
		}
		// The gateway checks this again in its write transaction. If a new
		// revision arrives during the git check, this report cannot count.
		if q.Commit != view.Change.HeadCommit {
			return out, fmt.Errorf("commit %s is not the head of change %s (now at %s)", q.Commit, q.ChangeID, view.Change.HeadCommit)
		}
		folder, err := d.deliveryMergeRepo(ctx, sid, info, view.Change.Project)
		if err != nil {
			return out, err
		}
		kind, err := deliveryMergeKind(ctx, folder, q.Commit, q.Fields[protocol.FieldMergedCommit])
		if err != nil {
			return out, err
		}
		contains := kind != ""
		q.MergeContainsHead = &contains
		delete(q.Fields, "merge_kind")
		if contains {
			q.Fields["merge_kind"] = kind
		}
	}
	// Fill an omitted release tag when the local repository has a tag that
	// contains the merged commit. An explicit tag remains the reporter's
	// evidence, and repositories without local tags can still report a release.
	if q.Step == protocol.StepRelease && q.AfterMerge && q.Result == protocol.StepResultPass && q.Fields[protocol.FieldTag] == "" {
		var view protocol.ChangeView
		if err := d.deliveryCall(ctx, protocol.FrameChangeGet, protocol.ChangeGetRequest{ChangeID: q.ChangeID}, &view); err != nil {
			return out, err
		}
		if q.Commit == view.Change.MergedCommit && protocol.ValidCommit(q.Commit) {
			folder, err := d.deliveryMergeRepo(ctx, sid, info, view.Change.Project)
			if err != nil {
				return out, err
			}
			tags, err := gitOut(ctx, folder, "tag", "--contains", q.Commit, "--sort=-version:refname")
			if err == nil && tags != "" {
				if q.Fields == nil {
					q.Fields = make(map[string]string)
				}
				q.Fields[protocol.FieldTag] = strings.SplitN(tags, "\n", 2)[0]
			}
		}
	}
	if err := d.deliveryCall(ctx, protocol.FrameStepReport, q, &out); err != nil {
		return out, err
	}
	out.Change = fillChangeView(out.Change)
	return out, nil
}

// checkStartedWorker checks with the gateway that session is a worker that
// caller started, on any machine.
func (d *Daemon) checkStartedWorker(ctx context.Context, caller, session string) error {
	raw, err := d.call(ctx, "query.agent", protocol.QueryAgent{SessionID: session})
	if err != nil {
		return fmt.Errorf("done_by %s: %v", session, err)
	}
	var r struct {
		Agent protocol.AgentView `json:"agent"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return fmt.Errorf("done_by %s: %v", session, err)
	}
	if r.Agent.Worker == nil || r.Agent.Worker.Owner != caller {
		return fmt.Errorf("done_by %s is not a worker you started: name a worker you started, or leave done_by out when you did the work", session)
	}
	return nil
}

// changesFind reads one change with change.get, or a page of changes with
// change.list. An empty sid is the owner's read (changes_owner_find): it has no
// session, so it has no "me".
func (d *Daemon) changesFind(ctx context.Context, sid string, a protocol.ChangesFindArgs) (protocol.ChangesFindResult, error) {
	out := protocol.ChangesFindResult{Items: []protocol.ChangeView{}}
	caller := ""
	switch a.Caller {
	case "", protocol.ChangesCallerAnyone:
	case protocol.ChangesCallerMe:
		if sid == "" {
			return out, errors.New("caller \"me\" needs an agent session: the owner reads every change, so leave caller out")
		}
		caller = sid
	default:
		return out, fmt.Errorf("caller must be %q or %q", protocol.ChangesCallerMe, protocol.ChangesCallerAnyone)
	}
	detail, err := changesDetail(a.Detail, sid)
	if err != nil {
		return out, err
	}
	if a.Change != "" {
		var view protocol.ChangeView
		if err := d.deliveryCall(ctx, protocol.FrameChangeGet, protocol.ChangeGetRequest{ChangeID: a.Change}, &view); err != nil {
			return out, err
		}
		out.Items, out.Total = []protocol.ChangeView{fillChangeView(view)}, 1
		return out, nil
	}
	var page protocol.ChangeListResult
	q := protocol.ChangeListRequest{Project: a.Project, State: a.State, Caller: caller, Limit: a.Limit, After: a.Cursor, IfVersion: a.IfVersion, IfETag: a.IfETag, WantETag: a.WantETag, Lite: a.Lite}
	if err := d.deliveryCall(ctx, protocol.FrameChangeList, q, &page); err != nil {
		return out, err
	}
	out.ETag = page.ETag
	if page.NotModified {
		out.NotModified = true
		return out, nil
	}
	for _, v := range page.Changes {
		if detail == protocol.ChangesDetailConcise {
			v = conciseChangeView(v)
		}
		out.Items = append(out.Items, fillChangeView(v))
	}
	out.Total, out.NextCursor = len(out.Items), page.Next
	if page.Next != "" {
		out.Note = "total counts this page; pass next_cursor as cursor for more"
	}
	return out, nil
}

// ownerStepReport reports the owner's try of a released change from the TUI.
// It is the owner's own report: the owner is not the caller or the step's
// owner, so the gateway accepts it only for the after-merge verify step, on
// the merged commit.
func (d *Daemon) ownerStepReport(ctx context.Context, a protocol.ChangesOwnerReportArgs) (protocol.StepReportResult, error) {
	var out protocol.StepReportResult
	session := d.ownerSessionID()
	if session == "" {
		return out, errors.New("the owner session is not registered yet (is the gateway reachable?)")
	}
	var view protocol.ChangeView
	if err := d.deliveryCall(ctx, protocol.FrameChangeGet, protocol.ChangeGetRequest{ChangeID: a.Change}, &view); err != nil {
		return out, err
	}
	c := view.Change
	if c.State != protocol.ChangeMerged {
		return out, fmt.Errorf("change %s is %s, not merged: only a released change can be tried", c.ID, c.State)
	}
	if !protocol.ValidCommit(c.MergedCommit) {
		return out, fmt.Errorf("change %s has no merged commit to check", c.ID)
	}
	q := protocol.StepReportRequest{SessionID: session, ChangeID: c.ID,
		StepRef: protocol.StepRef{Step: protocol.StepVerify, AfterMerge: true},
		Result:  a.Result, Commit: c.MergedCommit, DoneBy: protocol.EvidenceByOwner, Note: a.Note}
	if err := q.Validate(); err != nil {
		return out, err
	}
	if err := d.deliveryCall(ctx, protocol.FrameStepReport, q, &out); err != nil {
		return out, err
	}
	out.Change = fillChangeView(out.Change)
	return out, nil
}

// changesDetail resolves the detail of a list of changes. An agent's list is
// concise unless it asks for full rows. The owner's read has no session and
// stays full, because the TUI reads rows in full.
func changesDetail(detail, sid string) (string, error) {
	switch detail {
	case "":
		if sid != "" {
			return protocol.ChangesDetailConcise, nil
		}
		return protocol.ChangesDetailFull, nil
	case protocol.ChangesDetailConcise, protocol.ChangesDetailFull:
		return detail, nil
	}
	return "", fmt.Errorf("detail must be %s or %s, not %q", protocol.ChangesDetailConcise, protocol.ChangesDetailFull, detail)
}

// conciseChangeView is a list row of agent_changes_find: what picks the next
// step. It keeps the change's own fields and the steps that are ready, running
// or failed, with their owners. A running step keeps its claimer in its note.
// A failed step stays so the row shows what failed and who has to act; its
// evidence and note stay with the full read. It drops the done checklist, the
// origin details, the next list, the handback check, and every other step
// (waiting, skipped, passed, closed and so on). detail full keeps all of it.
func conciseChangeView(v protocol.ChangeView) protocol.ChangeView {
	c := v.Change
	c.Done = nil
	c.Origin = protocol.ChangeOrigin{Kind: c.Origin.Kind}
	out := protocol.ChangeView{Change: c, Steps: []protocol.StepStatus{}}
	for _, st := range v.Steps {
		switch st.State {
		case protocol.StepStateReady, protocol.StepStateRunning, protocol.StepStateFailed:
		default:
			continue
		}
		st.Missing, st.Evidence = nil, nil
		if st.State == protocol.StepStateFailed {
			st.Note = ""
		}
		out.Steps = append(out.Steps, st)
	}
	return out
}

// fillChangeView makes the lists the tool schemas require non-nil.
func fillChangeView(v protocol.ChangeView) protocol.ChangeView {
	if v.Steps == nil {
		v.Steps = []protocol.StepStatus{}
	}
	return v
}

// deliveryRecordTimeout is how long one gateway step of a hand-back may take.
// The git reads and the remote check share this limit. The push and the change
// record each get one of their own, so a slow step does not use up the next
// one's time. The hand-back goes on without the record after it.
const deliveryRecordTimeout = 10 * time.Second

// deliveryBudget is deliveryRecordTimeout, or the test value that replaces it.
func (d *Daemon) deliveryBudget() time.Duration {
	if d.cfg.testDeliveryRecordTimeout > 0 {
		return d.cfg.testDeliveryRecordTimeout
	}
	return deliveryRecordTimeout
}

// frictionReportTimeout bounds the best-effort send of a hand-back's friction
// list, so an unreachable gateway does not hold the notice long.
const frictionReportTimeout = 3 * time.Second

// reportFriction sends a hand-back's friction list to the gateway. It never
// fails the hand-back: a lost report is better than a lost task.
func (d *Daemon) reportFriction(ctx context.Context, w *worker, entries []protocol.FrictionEntry, changeID string) {
	if len(entries) == 0 {
		return
	}
	d.wmu.Lock()
	project, harness, model, sid := w.project, w.harness, w.model, w.sessionID
	d.wmu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), frictionReportTimeout)
	defer cancel()
	var out protocol.FrictionReportResult
	q := protocol.FrictionReportRequest{SessionID: sid, Project: project, ChangeID: changeID, Harness: harness, Model: model, Entries: entries}
	if err := d.deliveryCall(ctx, protocol.FrameFrictionReport, q, &out); err != nil {
		d.Logf("worker.friction worker=%s session=%s entries=%d error=%q", w.id, sid, len(entries), err.Error())
	}
}

// cleanDiffStat makes a diff stat safe for a message: valid UTF-8 with no
// terminal controls.
func cleanDiffStat(stat string) string {
	stat = strings.ToValidUTF8(stat, "?")
	return strings.Map(func(r rune) rune {
		if (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f {
			return ' '
		}
		return r
	}, stat)
}

// deliveryDiffStat bounds the summary and removes terminal controls before it
// is sent to the gateway. Keep truncation on a UTF-8 boundary.
func deliveryDiffStat(stat string) string {
	stat = cleanDiffStat(stat)
	if len(stat) <= protocol.MaxDiffStatBytes {
		return stat
	}
	const tail = "\n... (truncated)"
	end := protocol.MaxDiffStatBytes - len(tail)
	for end > 0 && !utf8.RuneStart(stat[end]) {
		end--
	}
	return stat[:end] + tail
}

const handbackUncommittedPushProblem = "the branch was not pushed for the remote step owner because the worktree has uncommitted changes"

// changeAtHead returns the change of project at head, in state, whose caller is
// owner. A hand-back that commits nothing beyond a recorded head records
// nothing.
func (d *Daemon) changeAtHead(ctx context.Context, project, base, owner, state string) string {
	if project == "" || owner == "" || !protocol.ValidCommit(base) {
		return ""
	}
	var list protocol.ChangeListResult
	q := protocol.ChangeListRequest{Project: project, State: state, Caller: owner, Limit: 100} // the change.list maximum
	if err := d.deliveryCall(ctx, protocol.FrameChangeList, q, &list); err != nil {
		return ""
	}
	for _, v := range list.Changes {
		if v.Change.HeadCommit == base && v.Change.Caller == owner {
			return v.Change.ID
		}
	}
	return ""
}

// keptChangeFollows reports whether a hand-back on branch, at head, continues
// the change the worker kept. It does when that change is on the same branch,
// or when the branch holds the change's head: the work moved to a new branch
// and the change follows it. Any other branch holds other work, and the kept
// change keeps its branch, head and evidence. A change that is not open is left
// to the submit, which refuses it. A change that cannot be read keeps the old
// behaviour.
func (d *Daemon) keptChangeFollows(ctx context.Context, dir, kept, project, branch, head string) bool {
	var view protocol.ChangeView
	if err := d.deliveryCall(ctx, protocol.FrameChangeGet, protocol.ChangeGetRequest{ChangeID: kept}, &view); err != nil {
		return true
	}
	c := view.Change
	if c.Project != project || c.State != protocol.ChangeOpen || c.Branch == branch {
		return true
	}
	// A head that git cannot find in this repository is not held by the branch.
	_, err := gitOut(ctx, dir, "merge-base", "--is-ancestor", c.HeadCommit, head)
	return err == nil
}

// handbackDiffBase is the commit a change is measured from: the merge-base of
// its head with the project's default branch. A worker that rebased onto a
// newer default branch would otherwise count other people's commits in its
// diff stat, because its start commit is no longer an ancestor. A
// local default branch can be behind its remote, so the newest merge-base wins:
// a stale local main would count every commit the remote got since. A missing
// default branch or merge-base keeps the start commit.
func handbackDiffBase(ctx context.Context, dir, start, head string) string {
	if !protocol.ValidCommit(start) || !protocol.ValidCommit(head) {
		return start
	}
	if base := defaultMergeBase(ctx, dir, head); base != "" {
		return base
	}
	return start
}

// defaultMergeBase is the newest merge-base of head with the project's default
// branch, local or origin. It is "" when there is no default branch or no
// merge-base.
func defaultMergeBase(ctx context.Context, dir, head string) string {
	if !protocol.ValidCommit(head) {
		return ""
	}
	target := cleanupDefaultBranch(ctx, dir, "")
	if target == "" {
		return ""
	}
	var base string
	for _, ref := range []string{target, "origin/" + target} {
		candidate, err := gitOut(ctx, dir, "merge-base", ref, head)
		if err != nil || !protocol.ValidCommit(candidate) {
			continue
		}
		if base == "" || candidate == base {
			base = candidate
			continue
		}
		if _, err := gitOut(ctx, dir, "merge-base", "--is-ancestor", base, candidate); err == nil {
			base = candidate
		}
	}
	return base
}

// recordHandbackChange submits the change of a worker's complete hand-back
// (origin worker), after commitAtHandback made the head hold the work. The
// caller is the worker's owner. A continued worker carries the change of the
// worker it continues (its new branch has no open change yet), so the change
// follows the work. A worker with no worktree has no branch of its own and
// records nothing, and neither does a branch with no commit beyond its base.
//
// It never fails the hand-back: it returns the change ID, or the error for the
// notice's "delivery record:" line. A gateway that does not know change.submit
// gives neither.
func (d *Daemon) recordHandbackChange(ctx context.Context, w *worker, check *protocol.HandbackCheck, visual ...protocol.VisualEvidence) (changeID, problem string) {
	rec := d.submitHandbackChange(ctx, w, check, "", visual...)
	return rec.changeID, rec.problem
}

// handbackRecord is what submitHandbackChange did.
type handbackRecord struct {
	changeID, problem string
	// offline is true when the gateway link was down.
	offline bool
	// pick is the branch and head the change records.
	pick handbackHead
}

// submitHandbackChange is recordHandbackChange that also says whether the
// submit failed only because this daemon had no gateway link. A saved
// hand-back then waits for the next connect instead of sending its notice
// without the change.
func (d *Daemon) submitHandbackChange(ctx context.Context, w *worker, check *protocol.HandbackCheck, report string, visual ...protocol.VisualEvidence) (rec handbackRecord) {
	return d.submitHandbackChangeFrom(ctx, w, check, report, "", visual...)
}

// submitHandbackChangeFrom is submitHandbackChange with the branch head from
// before the daemon committed the hand-back's leftovers, so a claimed head is
// still the change's head.
func (d *Daemon) submitHandbackChangeFrom(ctx context.Context, w *worker, check *protocol.HandbackCheck, report, beforeCommit string, visual ...protocol.VisualEvidence) (rec handbackRecord) {
	d.wmu.Lock()
	dir, branch, base, owner, sid := w.worktree, w.branch, w.base, w.owner, w.sessionID
	harness, model, title, kept := w.harness, w.model, w.title, w.changeID
	difficulty := first(w.difficultyUsed, w.difficultyAsked)
	project, mainPath := w.project, w.mainPath
	d.wmu.Unlock()
	if dir == "" || branch == "" || owner == "" {
		return rec
	}
	// The push and its retries run in the project's main repository. The branch
	// and its commits live there, and the worktree folder can be removed while a
	// retry waits. Without a main path, the folder is the only repository known.
	repo := first(mainPath, dir)
	timeout := d.deliveryBudget()
	// The git reads and the remote check share this limit. The push and the
	// record get their own, below.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	fail := func(err error) handbackRecord {
		d.Logf("worker.delivery_record worker=%s session=%s branch=%s error=%q", w.id, sid, branch, err.Error())
		rec.problem, rec.offline = strings.Join(strings.Fields(err.Error()), " "), errors.Is(err, errNotConnected)
		return rec
	}
	// The change belongs to the project the worker was started for. Its
	// worktree is a folder named after the worker, so a repo read of it must
	// never name the project. With no project on record there is nothing to
	// file under: say so instead of guessing one.
	if project == "" {
		return fail(errors.New("the worker's start record names no project, so its change was not recorded"))
	}
	// The work may be on a branch the worker moved to, not the start branch,
	// or on a head the worker pushed or named (pickHandbackHead).
	pick, err := pickHandbackHead(ctx, dir, branch, base, report, beforeCommit)
	branch, head := pick.branch, pick.head
	rec.pick = pick
	if err != nil {
		return fail(err)
	}
	// A claimed head is the change as the worker handed it back: the daemon's
	// leftover commit goes on the branch, not into the recorded head.
	uncommitted := false
	if pick.claimed == "" {
		if uncommitted, err = branchUncommitted(ctx, dir, branch); err != nil {
			return fail(err)
		}
	}
	if !slices.Contains(protocol.DifficultyLevels, difficulty) {
		difficulty = ""
	}
	if !protocol.ValidCommit(base) {
		base = ""
	}
	// A continue starts at the previous worker's head. That head can still
	// hold unrecorded work, so measure it against the default branch.
	diffBase := base
	// The default branch itself holds the worker's commits. Measuring against
	// it would hide all of that work and skip the push and delivery record.
	if branch != cleanupDefaultBranch(ctx, dir, "") {
		diffBase = handbackDiffBase(ctx, dir, base, head)
	}
	if diffBase != "" && head == diffBase && !uncommitted {
		d.Logf("worker.delivery_record worker=%s session=%s branch=%s skipped: no commits beyond the base %s", w.id, sid, branch, base)
		return handbackRecord{}
	}
	if head == base && !uncommitted && d.changeAtHead(ctx, project, head, owner, protocol.ChangeListAny) != "" {
		return handbackRecord{}
	}
	// Only a worker that carries a change revises it: a continue, which keeps
	// the change ID on the worker record, or a worker back on its own change's
	// branch. A worker started from another open change's branch records its
	// work as a change of its own, so that change keeps its revision, head,
	// title and accept.
	if kept != "" && !d.keptChangeFollows(ctx, dir, kept, project, branch, head) {
		kept = ""
	}
	q := protocol.ChangeSubmitRequest{WithWorkerNotice: true, SessionID: owner, ChangeID: kept, Project: project, Branch: branch, BaseCommit: diffBase,
		HeadCommit: head, Uncommitted: uncommitted, Title: strings.TrimSpace(strings.SplitN(title, "\n", 2)[0]), Difficulty: difficulty,
		HandbackCheck: check, Origin: protocol.ChangeOrigin{Kind: protocol.OriginWorker, WorkerID: w.id, SessionID: sid, Model: model}}
	if len(visual) > 0 {
		q.Origin.VisualEvidence = &visual[0]
	}
	if diffBase != "" {
		if stat, err := gitOut(ctx, dir, "diff", "--stat", diffBase); err == nil {
			q.DiffStat = deliveryDiffStat(stat)
		}
	}
	if model != "" {
		q.Origin.ModelFamily = protocol.ModelFamily(harness, model)
	}
	if err := q.Validate(); err != nil {
		return fail(err)
	}
	var pushProblem string
	var failedPush *handbackPushJob
	if d.needsHandbackPush(ctx, w, project, owner, sid, branch) {
		if uncommitted {
			pushProblem = handbackUncommittedPushProblem
		} else {
			pushCtx, stopPush := context.WithTimeout(context.WithoutCancel(ctx), timeout)
			var pushErr error
			pushProblem, failedPush, pushErr = d.pushHandbackCommit(pushCtx, repo, branch, head, true, timeout)
			stopPush()
			if failedPush != nil {
				d.Logf("worker.handback_push worker=%s session=%s branch=%s head=%s result=%s error=%q", w.id, sid, branch, shortHash(head), failedPush.outcome(), pushErrorText(pushErr))
			}
		}
	}
	// The record goes after the push, so a remote step owner that gets its task
	// can fetch the branch. It has its own budget. A push still running when
	// its wait ends is not waited for: the notice says it is still running.
	// A pending record retry of this line holds an older head. Make this head the
	// latest first, so that retry stops before it can send the older head.
	if line := d.recordLineOf(w.id); line != nil {
		line.setHead(head)
	}
	recordCtx, stopRecord := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	out, err := d.submitChangeRequest(recordCtx, &q)
	stopRecord()
	if err != nil {
		rec = fail(err)
		if !rec.offline && retryableRecordError(err) && d.scheduleHandbackRecordRetry(w, q) {
			rec.problem += "; " + handbackRecordRetryProblem
		}
	} else {
		rec.changeID = out.Change.Change.ID
		d.wmu.Lock()
		w.changeID = rec.changeID
		d.wmu.Unlock()
		d.Logf("worker.delivery_record worker=%s session=%s change=%s revision=%d head=%s claimed=%s", w.id, sid, rec.changeID, out.Change.Change.Revision, head, pick.claimed)
	}
	// The push retry starts whether or not the record landed: the branch needs
	// origin either way. A push still running joins that retry, which takes
	// the push's result.
	if failedPush != nil {
		failedPush.changeID = rec.changeID
		d.scheduleHandbackPushRetry(w, *failedPush)
	}
	if pushProblem != "" {
		if rec.problem != "" {
			pushProblem += "; " + rec.problem
		}
		rec.problem = pushProblem
	}
	return rec
}

// submitChangeRequest sends change.submit. A kept change that is merged or
// closed takes no new head, so the work goes in again as a new change.
func (d *Daemon) submitChangeRequest(ctx context.Context, q *protocol.ChangeSubmitRequest) (protocol.ChangeSubmitResult, error) {
	var out protocol.ChangeSubmitResult
	err := d.deliveryCall(ctx, protocol.FrameChangeSubmit, *q, &out)
	if err != nil && q.ChangeID != "" && strings.Contains(err.Error(), "takes no new head") {
		q.ChangeID = ""
		out = protocol.ChangeSubmitResult{}
		err = d.deliveryCall(ctx, protocol.FrameChangeSubmit, *q, &out)
	}
	return out, err
}

// needsHandbackPush asks the gateway whether a remote caller, step owner or
// merger needs the worker's branch on origin. On error it returns true so a
// branch is not left stranded off origin.
func (d *Daemon) needsHandbackPush(ctx context.Context, w *worker, project, owner, sid, branch string) bool {
	var plan protocol.DeliveryNeedsPushResult
	if err := d.deliveryCall(ctx, protocol.FrameDeliveryNeedsPush, protocol.DeliveryNeedsPushRequest{Project: project, CallerSessionID: owner}, &plan); err != nil {
		// Without an answer, a remote step owner may still need the branch.
		// Push it rather than leave it off origin.
		d.Logf("worker.delivery_record worker=%s session=%s branch=%s needs_push_error=%q", w.id, sid, branch, err.Error())
		return true
	}
	return plan.NeedsPush
}

func pushErrorText(err error) string {
	if err == nil {
		return ""
	}
	return redact.Cut(strings.Join(strings.Fields(redact.Secrets(err.Error())), " "), 300)
}

// pushHandbackCommit pushes head to origin/branch using the shared push path.
// repo is the project's main repository. The push waits half the record budget
// and is not killed when that wait ends: it runs on under the git limit, and
// the returned job's running channel carries its result to the retry. When
// allowLease is true (complete hand-backs), a rebased agent-net/ worker branch
// uses --force-with-lease; incomplete hand-backs push without force.
func (d *Daemon) pushHandbackCommit(ctx context.Context, repo, branch, head string, allowLease bool, timeout time.Duration) (string, *handbackPushJob, error) {
	tracked, _ := gitOut(ctx, repo, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+branch)
	job := handbackPushJob{dir: repo, branch: branch, head: head, tracked: tracked,
		lease:        allowLease && tracked != "" && strings.HasPrefix(branch, "agent-net/") && branch != cleanupDefaultBranch(ctx, repo, ""),
		workerPushed: tracked == head}
	// The push goroutine has its own copy of the job. The caller writes the
	// job's change ID and running channel on this side only.
	started := job
	done := make(chan error, 1)
	push := func() { done <- d.pushHandbackBranch(d.handbackPushContext(), started) }
	// goBackground refuses once the daemon stops. Then the push runs here, as
	// writeLater does, and the wait below takes its result at once.
	if !d.goBackground(push) {
		push()
	}
	wait := time.NewTimer(timeout / 2)
	defer wait.Stop()
	select {
	case pushErr := <-done:
		if pushErr != nil {
			return handbackPushFirstProblem, &job, pushErr
		}
		if tracked != head {
			// This push is the daemon's, not one the worker made.
			markDaemonPush(ctx, repo, branch, head)
		}
		return "", nil, nil
	case <-wait.C:
		job.running = done
		return handbackPushRunningProblem, &job, nil
	}
}

// pushIncompleteHandback pushes a blocked, failed or partial hand-back's branch
// when it has commits beyond its base, without force and without recording a
// delivery change. It returns the branch it considered, whether it pushed, and
// any push failure text.
func (d *Daemon) pushIncompleteHandback(ctx context.Context, w *worker) (branch string, pushed bool, problem string) {
	d.wmu.Lock()
	dir, startBranch, base, owner, sid, project, mainPath := w.worktree, w.branch, w.base, w.owner, w.sessionID, w.project, w.mainPath
	d.wmu.Unlock()
	if dir == "" || startBranch == "" || owner == "" || project == "" {
		return "", false, ""
	}
	repo := first(mainPath, dir) // the push runs in the main repository, see submitHandbackChangeFrom
	timeout := deliveryRecordTimeout
	if d.cfg.testDeliveryRecordTimeout > 0 {
		timeout = d.cfg.testDeliveryRecordTimeout
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	branch = handbackBranch(ctx, dir, startBranch, base)
	head, err := gitBranchHead(ctx, dir, branch)
	if err != nil {
		return "", false, ""
	}
	if !protocol.ValidCommit(base) {
		base = ""
	}
	diffBase := base
	if branch != cleanupDefaultBranch(ctx, dir, "") {
		diffBase = handbackDiffBase(ctx, dir, base, head)
	}
	if diffBase != "" && head == diffBase {
		return "", false, ""
	}
	if !d.needsHandbackPush(ctx, w, project, owner, sid, branch) {
		return "", false, ""
	}
	var failedPush *handbackPushJob
	var pushErr error
	problem, failedPush, pushErr = d.pushHandbackCommit(ctx, repo, branch, head, false, timeout)
	if failedPush != nil {
		d.Logf("worker.handback_push worker=%s session=%s branch=%s head=%s result=%s error=%q", w.id, sid, branch, shortHash(head), failedPush.outcome(), pushErrorText(pushErr))
		d.scheduleHandbackPushRetry(w, *failedPush)
		return branch, false, problem
	}
	d.Logf("worker.handback_push worker=%s session=%s branch=%s head=%s result=pushed", w.id, sid, branch, shortHash(head))
	return branch, true, ""
}

// A step owner may work in its own project. Use the target project's local
// registration in that case, never a path from another machine's change.
func (d *Daemon) deliveryMergeRepo(ctx context.Context, sid string, info protocol.SessionInfo, project string) (string, error) {
	contextProject, err := d.deliveryContextProject(ctx, sid)
	if err != nil {
		return "", fmt.Errorf("cannot resolve session's repo context: %w", err)
	}
	if contextProject == project && info.Repo.Project == project && info.Repo.Root != "" {
		return first(info.Repo.Worktree, info.Repo.Root), nil
	}
	raw, err := d.call(ctx, "query.projects", protocol.QueryProjects{})
	if err != nil {
		return "", fmt.Errorf("cannot find merge repository: %w", err)
	}
	var projects protocol.ProjectsResult
	if err := json.Unmarshal(raw, &projects); err != nil {
		return "", fmt.Errorf("cannot read merge repositories: %w", err)
	}
	folder := ""
	for _, p := range projects.Projects {
		if p.NodeID != d.cfg.NodeID || p.Name != project {
			continue
		}
		if folder != "" && folder != p.Path {
			return "", fmt.Errorf("more than one local repository for project %q: report the merge from a session in the target repository", project)
		}
		folder = p.Path
	}
	if folder == "" {
		return "", fmt.Errorf("no local repository for project %q: report the merge from a session in that repository or register its local path", project)
	}
	return folder, nil
}

// deliveryMergeKind verifies how merged holds head: by ancestry ("merge"), by
// the exact tree of a squash ("squash"), or as a cherry-pick whose patch is the
// patch of every commit of head ("cherry"). It returns "" when merged does not
// hold head. A squash check that could not run (an old git) does not hide a
// cherry-pick: its error is returned only when no kind matched.
func deliveryMergeKind(ctx context.Context, folder, head, merged string) (string, error) {
	kind, err := gitOut(ctx, folder, "cat-file", "-t", merged)
	if err != nil || kind != "commit" {
		return "", nil
	}
	if _, err = gitOut(ctx, folder, "merge-base", "--is-ancestor", head, merged); err == nil {
		return "merge", nil
	}
	squashed, squashErr := deliveryMergeIsSquash(ctx, folder, head, merged)
	if squashed {
		return "squash", nil
	}
	if cleanupCherryMerged(ctx, folder, head, merged) {
		return "cherry", nil
	}
	return "", squashErr
}

// deliveryMergeIsSquash reports whether merged is a one-parent commit whose tree
// is what merging head into that parent produces.
func deliveryMergeIsSquash(ctx context.Context, folder, head, merged string) (bool, error) {
	parents, err := gitOut(ctx, folder, "rev-list", "--parents", "-n", "1", merged)
	parts := strings.Fields(parents)
	if err != nil || len(parts) != 2 {
		return false, nil
	}
	version, err := gitOut(ctx, folder, "--version")
	var major, minor int
	if err != nil || func() bool { _, e := fmt.Sscanf(version, "git version %d.%d", &major, &minor); return e != nil }() {
		return false, fmt.Errorf("cannot determine git version for squash verification: %s", version)
	}
	if major < 2 || (major == 2 && minor < 38) {
		return false, fmt.Errorf("squash verification requires git 2.38 or newer; found %s", version)
	}
	tree, err := gitOut(ctx, folder, "merge-tree", "--write-tree", parts[1], head)
	if err != nil {
		return false, nil
	}
	actual, err := gitOut(ctx, folder, "rev-parse", merged+"^{tree}")
	return err == nil && tree == actual, nil
}
