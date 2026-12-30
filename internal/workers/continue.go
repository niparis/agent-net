package workers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/model"
	"github.com/niparis/agent-net/internal/protocol"
)

// supportsContinueJudge asks the machine whether its daemon judges a changed
// continue brief before the pick. An older daemon answers without the field,
// so the continue keeps the stored label as before instead of waiting for a
// frame that daemon does not know.
func (c *Coordinator) supportsContinueJudge(ctx context.Context, target NodeCall) bool {
	if target == nil {
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	raw, err := target(cctx, "cto.worker_capabilities", nil)
	if err != nil {
		return false
	}
	var caps struct {
		ContinueJudge bool `json:"continue_judge"`
	}
	return json.Unmarshal(raw, &caps) == nil && caps.ContinueJudge
}

// judgeContinuedBrief asks the machine that ran the worker to judge the brief
// a continue runs with the caller's added work, before the pick. It reports
// false when the machine cannot answer: the continue then keeps the stored
// label as before.
func (c *Coordinator) judgeContinuedBrief(ctx context.Context, target NodeCall, session, requester, added string, brief *protocol.WorkerBrief) (*protocol.WorkerAssessment, bool) {
	if target == nil || added == "" {
		return nil, false
	}
	cctx, cancel := context.WithTimeout(ctx, continueJudgeWait)
	defer cancel()
	raw, err := target(cctx, "worker.continue_judge", protocol.WorkerContinueJudge{Session: session, Requester: requester, Task: added, Brief: brief})
	if err != nil {
		c.logf("worker.continue_judge", "session", session, "err", err)
		return nil, false
	}
	answer, err := decode[protocol.WorkerContinueBrief](raw)
	if err != nil || answer.Assessment == nil || answer.Assessment.Label == "" {
		c.logf("worker.continue_judge", "session", session, "note", "no assessment in the answer")
		return nil, false
	}
	return answer.Assessment, true
}

// continueBrief is the structured brief of a continue, or nil when the caller
// gave only free text. The daemon uses it to show one current done list.
func continueBrief(p protocol.WorkerStartFrame) *protocol.WorkerBrief {
	b := protocol.WorkerBriefFromStart(p.WorkerStartRequest)
	if !b.Structured() {
		return nil
	}
	return &b
}

// workerContinue starts a new worker from an ended one. The gateway knows the
// node of each worker session, so it asks the machine that ran the old worker.
// The machine holds the old task and branch and checks the owner again.
func (c *Coordinator) workerContinue(ctx context.Context, nodeID string, p protocol.WorkerStartFrame, validate ...bool) (protocol.WorkerStartAnswer, error) {
	var none protocol.WorkerStartAnswer
	if len(p.NotFamily) > 0 {
		return none, reject("not_family cannot be used with continue; start a new worker for a different family")
	}
	if p.Machine != "" || p.Base != "" || p.Isolation != "" {
		return none, reject("a continued worker keeps the machine, the branch and the isolation of the old one")
	}
	old, ok, err := c.deps.WorkerForContinue(p.Continue, p.Owner)
	if err != nil {
		return none, err
	}
	if !ok || old.Worker == nil {
		return none, reject("no worker with the session or worker ID %q is known", p.Continue)
	}
	stands, err := c.deps.WorkerCallerStands(old.Worker.Owner, p.Owner)
	if err != nil {
		return none, err
	}
	if !stands {
		return none, reject("worker %s ended, and only the session that started it, or a live session of its agent, can continue it", old.SessionID)
	}
	// Whether the worker still runs is the machine's answer, not this store's:
	// a hand-back notice tells the owner that a message starts the worker
	// again, and the notice can reach the owner before the machine has
	// reported the end. The machine either waits for an end under way or
	// refuses with "still running". Its record is also the newer one.
	if p.Project != "" && old.Worker.Project != "" && !strings.EqualFold(p.Project, old.Worker.Project) {
		return none, reject("worker %s ran in project %q, not %q: a continued worker keeps its project", old.SessionID, old.Worker.Project, p.Project)
	}
	p.Harness = strings.TrimSpace(p.Harness)
	if p.Harness != "" && !protocol.WorkerHarnessSupported(p.Harness) {
		return none, reject("workers can run these harnesses: %s (not %q)", strings.Join(protocol.WorkerHarnesses, ", "), p.Harness)
	}
	target := c.conn(old.NodeID)
	queued, replay := ctx.Value(workerQueueKey{}).(*workerQueueAttempt)
	if target == nil {
		if replay {
			return c.EnqueueWorker(ctx, nodeID, p)
		}
		return none, reject("machine %s is offline, so worker %s cannot be continued", old.Hostname, old.SessionID)
	}
	// A continued worker starts a process too: its model resolution and its
	// pay-per-use note read the same owner-wide quotas as a new start.
	quotas := c.ownerQuotas(old.NodeID)
	if p.Effort != "" || p.Provider != "" {
		harness := p.Harness
		if harness == "" {
			harness = old.Harness
		}
		model := p.Model
		if model == "" {
			model = old.Model
		}
		p.Model = protocol.ParseModelSelection(harness, p.Provider, model, p.Effort).LegacyModel()
	}
	harness := p.Harness
	if harness == "" {
		harness = old.Harness
	}
	continuedModel := p.Model
	if continuedModel == "" {
		// The machine continues on the model of its own record: the model of
		// the worker's last run.
		if continuedModel, err = c.store.WorkerRunModel(old.SessionID, old.Model); err != nil {
			return none, err
		}
	}
	info, err := c.deps.NodesInfo()
	if err != nil {
		return none, err
	}
	var node *protocol.NodeView
	for i := range info.Nodes {
		if info.Nodes[i].NodeID == old.NodeID {
			node = &info.Nodes[i]
			break
		}
	}
	if node == nil {
		return none, reject("machine %s is offline, so worker %s cannot be continued", old.Hostname, old.SessionID)
	}
	p.Project = old.Worker.Project
	if !(len(validate) > 0 && validate[0]) {
		cands, err := c.WorkerQueueCandidates(ctx, []protocol.ProjectView{{NodeID: old.NodeID}}, func(id string) *protocol.NodeView {
			if id == node.NodeID {
				return node
			}
			return nil
		})
		if err != nil {
			return none, err
		}
		if len(cands) == 0 {
			return c.EnqueueWorker(ctx, nodeID, p)
		}
		if wait, err := c.shouldQueueWorker(ctx, cands); err != nil {
			return none, err
		} else if wait {
			return c.EnqueueWorker(ctx, nodeID, p)
		}
	}
	if p.Model != "" {
		for j := range node.Harnesses {
			hi := &node.Harnesses[j]
			if hi.Name != harness {
				continue
			}
			continuedModel, _, err = c.ResolveWorkerModel(node, hi, harness, p.Model, "", quotas)
			if err != nil {
				return none, err
			}
			break
		}
		p.Model = continuedModel
	}
	// A continued worker keeps its model, so its policy is the same-model row:
	// the locked checks still refuse a provider that cannot run now.
	scores, err := c.store.Scores()
	if err != nil {
		return none, err
	}
	// A model a caller names now carries the owner's approval, so it is his
	// choice for the paused-model rule (decision 0188).
	ownerNamed := modelNamed(p.Model)
	floors, err := c.store.WorkerFloors()
	if err != nil {
		return none, err
	}
	// A continue that names no model meets the picker's rules of today. A
	// continue that reused the old label uses the level stored with the
	// worker. When the caller adds work to the brief, the machine that ran the
	// worker judges the changed brief first, and the pick meets that level and
	// D; the machine records the same result, so the brief is judged once
	// (decision 0189, amended). A model the caller named is kept (decision 0188).
	var repick continueRepick
	assessment := old.Worker.Assessment
	taskJudged := false
	if p.Model == "" && p.Harness == "" && assessment != nil {
		if added := p.BriefText(); added != "" && !(len(validate) > 0 && validate[0]) && c.supportsContinueJudge(ctx, target) {
			if judged, ok := c.judgeContinuedBrief(ctx, target, old.SessionID, p.Owner, added, continueBrief(p)); ok {
				assessment, taskJudged = judged, true
			}
		}
		repick, err = c.repickContinue(node, assessment, harness, continuedModel, "", !(len(validate) > 0 && validate[0]))
		if err != nil {
			return none, err
		}
		if repick.moved {
			harness, continuedModel = repick.harness, repick.model
			p.Harness, p.Model = repick.harness, repick.model
		}
	}
	repick.note = joinModelNote([]string{repick.note})
	granted, gerr := c.Choose(ChooseRequest{
		Purpose:    model.PurposeContinueOrResume,
		Node:       withHarnessInstalled(node, harness),
		Candidates: []protocol.WorkerModelCandidate{{Name: harness + " " + continuedModel, Harness: harness, Model: continuedModel}},
		Difficulty: protocol.WorkerLevel(assessment),
		Quotas:     quotas,
		Floors:     floors,
		Scores:     scores,
		OwnerNamed: ownerNamed,
	})
	if gerr != nil {
		return none, reject("machine %s: %s", old.Hostname, joinModelNote(append(skipNotes(granted.Skips), repick.note)))
	}
	if !sameGrant(granted.Granted, harness, continuedModel) {
		return none, reject("the gate granted another model than the continued worker runs")
	}
	if len(validate) > 0 && validate[0] {
		return protocol.WorkerStartAnswer{NodeID: old.NodeID, Hostname: old.Hostname, Project: old.Worker.Project,
			Harness: harness, Model: continuedModel, ModelNote: repick.note}, nil
	}
	if repick.moved {
		// The pick's note and rows travel with the start, so a queued
		// continue records them when it runs, as a new start does.
		copied := *assessment
		copied.PickerNote, copied.PickRows, copied.PickQuota = repick.note, repick.rows, repick.quota
		assessment = &copied
	}
	cctx, cancel := context.WithTimeout(ctx, launchWait)
	defer cancel()
	taskID, err := c.store.WorkerTaskID(old.SessionID)
	if err != nil {
		return none, err
	}
	startRef := protocol.NewID("q")
	if replay {
		startRef = queued.id
	}
	done := p.Done
	if len(done) == 0 {
		done = c.store.StartDoneForSession(old.SessionID)
	}
	if err := c.store.TrackWorkerStartDone(startRef, old.NodeID, p.Owner, old.Worker.Project, p.Harness, old.Worker.Permissions, done); err != nil {
		return none, err
	}
	c.setStartTitle(startRef, protocol.WorkerTitle(p.Title, old.Worker.Title, startTitle(p)))
	defer c.launching(ctx, old.NodeID)()
	raw, err := target(cctx, "worker.continue", protocol.WorkerContinue{StartRef: startRef, Session: old.SessionID, Requester: p.Owner, FromCTO: p.FromCTO, TaskID: taskID,
		Harness: p.Harness, Model: p.Model, Task: p.BriefText(), Title: p.Title, Brief: continueBrief(p),
		Assessment: assessment, TaskJudged: taskJudged})
	if err != nil {
		if errors.Is(err, ErrNodeGone) || errors.Is(err, context.DeadlineExceeded) {
			_ = c.store.MarkStartUnknown(old.NodeID, startRef)
			return none, reject("machine %s did not start the worker: %v", old.Hostname, err)
		}
		c.Abandon(old.NodeID, startRef)
		return none, reject("machine %s refused the worker: %v", old.Hostname, err)
	}
	res, err := decode[protocol.WorkerContinued](raw)
	if err == nil && res.NoRoom {
		c.untrack(old.NodeID, startRef)
		return c.EnqueueWorker(ctx, nodeID, p)
	}
	if err == nil && res.SessionID != "" {
		if serr := c.store.StartSession(old.NodeID, startRef, res.SessionID); serr != nil {
			c.logf("error", "where", "start session", "err", serr)
		}
	}
	if err == nil && res.SessionID != "" && !res.Starting && !res.Queued {
		if cerr := c.store.CloseStart(old.NodeID, startRef, res.SessionID); cerr != nil {
			c.logf("error", "where", "close start", "err", cerr)
		}
	}
	if err != nil || (res.SessionID == "" && !res.Queued) {
		c.Abandon(old.NodeID, startRef)
	}
	var modelNote string
	if err == nil {
		if track, nerr := c.TrackNotes(old.NodeID, res.Harness, res.Model); nerr == nil {
			res.Track = track
		}
		modelNote = workerDifficultyLead(res.Assessment, protocol.WorkerLevel(res.Assessment))
		modelNote = appendModelNote(modelNote, repick.note)
		if res.Model != "" && protocol.PayPerUseProvider(res.Harness, res.Model, quotas) {
			modelNote = appendModelNote(modelNote, fmt.Sprintf("uses pay-per-use provider (%s)", protocol.ProfileProvider(res.Harness, res.Model)))
		}
	}
	if err == nil && res.Queued && res.QueueID != "" {
		c.event("worker.queued", old.NodeID, p.Owner, "",
			strings.TrimPrefix(c.deps.Pairs("project", res.Project, "harness", res.Harness, "model", res.Model, "owner", p.Owner,
				"queue", res.QueueID, "position", fmt.Sprint(res.Position), "continues", old.SessionID), " "))
		c.logf("worker.queued", "node", old.NodeID, "host", old.Hostname, "queue", res.QueueID,
			"project", res.Project, "harness", res.Harness, "model", res.Model, "owner", p.Owner, "position", res.Position,
			"reason", res.Reason, "continues", old.SessionID)
		return protocol.WorkerStartAnswer{NodeID: old.NodeID, Hostname: old.Hostname, Project: res.Project, Path: res.Path,
			Harness: res.Harness, Model: res.Model, ModelNote: modelNote, Title: res.Title, Queued: true, QueueID: res.QueueID, Position: res.Position, Reason: res.Reason,
			Permissions: old.Worker.Permissions, Track: res.Track}, nil
	}
	if err != nil || res.SessionID == "" {
		return none, reject("machine %s answered without a session", old.Hostname)
	}
	c.recordWorkerPickerNote(res.Assessment, res.SessionID, modelNote, repick.rows, repick.quota)
	event := "worker.started"
	if res.Starting {
		event = "worker.starting"
	}
	c.event(event, old.NodeID, res.SessionID, "",
		strings.TrimPrefix(c.deps.Pairs("project", res.Project, "harness", res.Harness, "model", res.Model, "owner", p.Owner,
			"continues", old.SessionID, "branch", res.Branch), " "))
	c.logf(event, "node", old.NodeID, "host", old.Hostname, "session", res.SessionID,
		"worker", res.WorkerID, "project", res.Project, "path", res.Path, "harness", res.Harness, "model", res.Model,
		"owner", p.Owner, "from_node", nodeID, "continues", old.SessionID, "worktree", res.Worktree, "branch", res.Branch)
	return protocol.WorkerStartAnswer{StartRef: startRef, Starting: res.Starting, SessionID: res.SessionID, NodeID: old.NodeID, Hostname: old.Hostname,
		Project: res.Project, Path: res.Path, Harness: res.Harness, Model: res.Model, ModelNote: modelNote, Title: res.Title,
		Worktree: res.Worktree, Branch: res.Branch, ProjectRules: res.ProjectRules, Task: res.Task,
		Permissions: old.Worker.Permissions, OSSandbox: res.OSSandbox, Track: res.Track}, nil
}

// withHarnessInstalled marks the harness a continued or resumed worker already
// ran on as present: the machine, not the gateway, decides whether it can still
// resume it. The other locked checks (auth, limit, exhaustion) still apply.
func withHarnessInstalled(node *protocol.NodeView, harness string) *protocol.NodeView {
	if node == nil {
		return &protocol.NodeView{Hostname: "this machine", Harnesses: []protocol.HarnessInfo{{Name: harness, SignedIn: "yes"}}}
	}
	for _, h := range node.Harnesses {
		if h.Name == harness {
			return node
		}
	}
	copied := *node
	copied.Harnesses = append(append([]protocol.HarnessInfo(nil), node.Harnesses...), protocol.HarnessInfo{Name: harness, SignedIn: "yes"})
	return &copied
}
