package workers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/model"
	"github.com/niparis/agent-net/internal/protocol"
)

// launchWait is how long the gateway waits for a machine to start a worker.
const launchWait = 75 * time.Second

// continueJudgeWait is how long the gateway waits for the machine that ran a
// worker to judge the changed brief of a continue. It is the judge's share of
// a start, the same wait the launch gets.
const continueJudgeWait = 75 * time.Second

// ErrNodeGone means the connection to the machine ended before it answered.
var ErrNodeGone = errors.New("node is not connected")

// ErrMachineOffline marks the refusal of a start whose machine is away, which
// a queued start waits out.
var ErrMachineOffline = errors.New("machine offline")

type machineOfflineRejection struct{ Rejection }

func (r machineOfflineRejection) Unwrap() error { return ErrMachineOffline }

func (r machineOfflineRejection) As(target any) bool {
	rejection, ok := target.(*Rejection)
	if ok {
		*rejection = r.Rejection
	}
	return ok
}

func rejectMachineOffline(hostname string) error {
	return machineOfflineRejection{Rejection(fmt.Sprintf("machine %s is offline", hostname))}
}

// workerRefused records a refused start as an event and a log line.
func (c *Coordinator) workerRefused(nodeID string, owner string, p protocol.WorkerStartFrame, reason string) {
	c.event("worker.refused", nodeID, owner, "",
		strings.TrimPrefix(c.deps.Pairs("project", p.Project, "harness", p.Harness, "model", p.Model, "reason", reason), " "))
	c.logf("worker.refused", "node", nodeID, "host", c.hostname(nodeID), "owner", owner,
		"project", p.Project, "harness", p.Harness, "model", p.Model, "reason", reason)
}

// projectsAtPath returns the project rows at exactly path on one machine, or
// on every machine when node is empty. A linked worktree of a known project
// matches its main tree.
func (c *Coordinator) projectsAtPath(path, node string) ([]protocol.ProjectView, error) {
	all, err := c.deps.Projects("")
	if err != nil {
		return nil, err
	}
	path = filepath.Clean(path)
	var out []protocol.ProjectView
	for _, v := range all {
		if node != "" && v.NodeID != node {
			continue
		}
		hit := v.Path == path
		for _, w := range v.Worktrees {
			hit = hit || w == path
		}
		if hit {
			out = append(out, v)
		}
	}
	return out, nil
}

// workerCandidates finds the project rows a start request can mean.
// An absolute path matches the main tree or a listed worktree of a known
// project. Else the name rule applies, and on each machine a registered
// folder wins over seen-only folders of the same name. For a project given by
// name with no machine named, a registration on any machine drops every
// seen-only folder of that name, so it never starts from a folder only seen.
// The caller's own folder (CallerPath) does not decide the machine: the room
// rule does, like any other start (decision 0018, amended). On the machine
// placement picks, it does decide the folder when that is the caller's machine.
func (c *Coordinator) workerCandidates(p protocol.WorkerStartFrame) ([]protocol.ProjectView, error) {
	onMachine := func(v protocol.ProjectView) bool {
		return p.Machine == "" || strings.EqualFold(v.Hostname, p.Machine) || v.NodeID == p.Machine
	}
	byPath := func(path, node string) ([]protocol.ProjectView, error) {
		out, err := c.projectsAtPath(path, node)
		if err != nil {
			return nil, err
		}
		keep := out[:0]
		for _, v := range out {
			if onMachine(v) {
				keep = append(keep, v)
			}
		}
		return keep, nil
	}
	if filepath.IsAbs(p.Project) {
		return byPath(p.Project, "")
	}
	projects, err := c.deps.Projects(p.Project)
	if err != nil {
		return nil, err
	}
	registered := map[string]bool{}
	for _, v := range projects {
		if strings.EqualFold(v.Name, p.Project) && v.Source != protocol.SourceSeen {
			registered[v.NodeID] = true
		}
	}
	// With no machine named, a registration on any machine decides: a folder
	// that only sessions used is never a candidate. A named machine keeps its
	// own rule, so its registered folder wins over its seen-only folders.
	anywhere := p.Machine == "" && len(registered) > 0
	var cands []protocol.ProjectView
	for _, v := range projects {
		if !strings.EqualFold(v.Name, p.Project) || !onMachine(v) {
			continue
		}
		if v.Source == protocol.SourceSeen && (anywhere || registered[v.NodeID]) {
			continue
		}
		cands = append(cands, v)
	}
	return cands, nil
}

func (c *Coordinator) Start(ctx context.Context, nodeID string, p protocol.WorkerStartFrame, validate ...bool) (protocol.WorkerStartAnswer, error) {
	var none protocol.WorkerStartAnswer
	began := time.Now()
	queuedRequest := p
	p.Project, p.Harness = strings.TrimSpace(p.Project), strings.TrimSpace(p.Harness)
	p.Model, p.Machine = protocol.CleanModel(p.Model), strings.TrimSpace(p.Machine)
	selection := protocol.ParseModelSelection(p.Harness, p.Provider, p.Model, p.Effort)
	p.Provider, p.Effort = selection.Provider, selection.Effort
	if selection.Model != "" && selection.Model != "auto" {
		p.Model = selection.LegacyModel()
		if p.Harness == "agy" {
			p.Model = selection.Model
		}
	}
	p.Continue, p.Title = strings.TrimSpace(p.Continue), strings.TrimSpace(p.Title)
	if err := protocol.ValidWorkerTitle(p.Title); err != nil {
		return none, reject("%v", err)
	}
	level := protocol.WorkerLevel(p.Assessment)
	if p.Assessment == nil && p.Level != "" {
		if _, err := protocol.DifficultyFit(0, p.Level, nil); err != nil {
			return none, reject("%v", err)
		}
		level = p.Level
	}
	difficultyAsked, difficultyUsed := level, level
	if p.Continue == "" && p.Project == "" {
		return none, reject("a worker needs a project")
	}
	if p.Harness != "" && !protocol.WorkerHarnessSupported(p.Harness) {
		return none, reject("workers can run these harnesses: %s (not %q)", strings.Join(protocol.WorkerHarnesses, ", "), p.Harness)
	}
	if p.Continue == "" && strings.TrimSpace(p.Task) == "" && strings.TrimSpace(p.Problem) == "" {
		return none, reject("a worker needs a problem")
	}
	if !protocol.ValidIsolation(p.Isolation) {
		return none, reject("isolation can be %q, %q or empty, not %q", protocol.IsolationWorktree, protocol.IsolationNone, p.Isolation)
	}
	// The caller must be a session of the sending node, and not a worker.
	owner, ok, err := c.deps.Agent(p.Owner)
	if err != nil {
		return none, err
	}
	if p.FromCTO && (!ok || owner.Harness != protocol.OwnerHarness) {
		return none, reject("CTO worker start requires an owner session")
	}
	if !ok || owner.NodeID != nodeID {
		return none, reject("owner session %q does not belong to this node", p.Owner)
	}
	if owner.Worker != nil {
		return none, reject("a worker cannot start workers")
	}
	ownerNamed := c.ownerNamedModel(p, owner)

	if p.Continue != "" {
		return c.workerContinue(ctx, nodeID, p, validate...)
	}

	// Which machine and folder.
	cands, err := c.workerCandidates(p)
	if err != nil {
		return none, err
	}
	if len(cands) == 0 {
		switch {
		case filepath.IsAbs(p.Project) && p.Machine != "":
			return none, reject("no known project at the path %q on machine %q (see `agent-net projects`)", p.Project, p.Machine)
		case filepath.IsAbs(p.Project):
			return none, reject("no known project at the path %q: register it with `agent-net projects add <path>` (see `agent-net projects`)", p.Project)
		case p.Machine != "":
			return none, reject("no project named %q on machine %q (see `agent-net projects`)", p.Project, p.Machine)
		}
		return none, reject("no project named %q is known: register it with `agent-net projects add <path>` (see `agent-net projects`)", p.Project)
	}
	// The owner's machine settings decide which of those machines may run it:
	// a reserved machine waits for a start that names it or asks for its tags.
	cands, err = c.filterMachineCapabilities(cands[0].Name, cands, p)
	if err != nil {
		return none, err
	}
	info, err := c.deps.NodesInfo()
	if err != nil {
		return none, err
	}
	nodeByID := func(id string) *protocol.NodeView {
		for i := range info.Nodes {
			if info.Nodes[i].NodeID == id {
				return &info.Nodes[i]
			}
		}
		return nil
	}
	if !p.Precheck && !(len(validate) > 0 && validate[0]) {
		cands, err = c.WorkerQueueCandidates(ctx, cands, nodeByID)
		if err != nil {
			return none, err
		}
		if len(cands) == 0 {
			return c.EnqueueWorker(ctx, nodeID, queuedRequest)
		}
	}
	nodes := map[string]bool{}
	for _, v := range cands {
		nodes[v.NodeID] = true
	}
	var machineNote string
	if len(nodes) > 1 {
		// Only fresh reports can place a start. The rest wait for a report.
		keep, note, missing := c.MostHeadroom(cands, nodeByID, p.Harness)
		if len(keep) == 0 && missing && !p.Precheck && !(len(validate) > 0 && validate[0]) {
			return c.EnqueueWorker(ctx, nodeID, p)
		}
		if len(keep) > 0 {
			cands, machineNote = keep, note
		}
	}
	// The caller's own folder chooses the folder, not the machine: when
	// placement picked the caller's machine, its exact folder wins over other
	// folders of the same project there (W17).
	if p.CallerProject && p.CallerPath != "" && cands[0].NodeID == nodeID {
		own, err := c.projectsAtPath(p.CallerPath, nodeID)
		if err != nil {
			return none, err
		}
		if len(own) > 0 {
			cands = own
		}
	}
	// One machine. Prefer the registered folder when seen folders also exist.
	pick := cands[0]
	paths := map[string]bool{}
	for _, v := range cands {
		paths[v.Path] = true
		if v.Source != protocol.SourceSeen && pick.Source == protocol.SourceSeen {
			pick = v
		}
	}
	if len(paths) > 1 {
		var ps []string
		for pth := range paths {
			ps = append(ps, pth)
		}
		sort.Strings(ps)
		return none, reject("%d folders named %q on %s (%s): pass one of these paths as project, or register one and unregister the others", len(ps), pick.Name, pick.Hostname, strings.Join(ps, ", "))
	}

	// The machine must be there, accept workers, and have the harness and model.
	node := nodeByID(pick.NodeID)
	// A waiting start stays for a machine that is away or still starting up.
	queued, replay := ctx.Value(workerQueueKey{}).(*workerQueueAttempt)
	if replay && (node == nil || !node.Online || node.Harnesses == nil) {
		return c.EnqueueWorker(ctx, nodeID, queuedRequest)
	}
	if node == nil || !node.Online {
		return none, rejectMachineOffline(pick.Hostname)
	}
	switch {
	case node.Launch == nil:
		return none, reject("machine %s runs an older agent-net that cannot start workers: upgrade it", node.Hostname)
	case !*node.Launch:
		return none, reject("machine %s does not accept workers (it was set up with --no-launch)", node.Hostname)
	case node.Harnesses == nil:
		return none, reject("machine %s has not reported its harnesses yet", node.Hostname)
	}
	// The subscriptions belong to the owner, not to one machine: read them
	// once, and let every quota decision of this start use that one reading.
	quotas := c.ownerQuotas(pick.NodeID)
	automatic := p.Model == "" || strings.EqualFold(p.Model, "auto")
	var automaticNote, harnessNote string
	if automatic && p.Precheck {
		// The picker needs the judge's level, so a precheck never runs it: a
		// level that the judge would lower must not refuse a start that can
		// run. Only what needs no level is checked: a named harness whose
		// whole account has no allowance left.
		if p.Harness != "" {
			if reason := protocol.QuotaHarnessRefusal(quotas, p.Harness); reason != "" {
				return none, c.refuseWithAlternative(ctx, nodeID, p, fmt.Sprintf("machine %s: %s", node.Hostname, reason))
			}
		}
		return protocol.WorkerStartAnswer{NodeID: pick.NodeID, Hostname: pick.Hostname, Project: pick.Name, Path: pick.Path}, nil
	}
	// One owner reading for the whole start: the subscriptions with the burn
	// of the running workers (decision 0162), and every other input of the
	// pick loaded once.
	in, err := c.pickInputs(node, p.Harness)
	if err != nil {
		return none, err
	}
	quotas = in.quotas
	protected, floors := in.protected, in.floors
	// The brief checks run after the judge's pass and before any pick or
	// launch. Validation calls skip them: they start no caller worker.
	// The brief lint's flags go back with the answer. They never refuse or hold.
	var briefFlags []protocol.BriefFlag
	briefRepoMS := int64(0)
	if !(len(validate) > 0 && validate[0]) && !c.skipBriefChecks() {
		var repo protocol.WorkerBriefRepo
		briefTarget := c.conn(pick.NodeID)
		if briefTarget != nil {
			briefCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			briefBegan := time.Now()
			raw, readErr := briefTarget(briefCtx, "worker.brief_repo", protocol.WorkerBriefRepoRequest{Path: pick.Path, Base: p.Base, Commits: protocol.BriefCommitIDs(p.BriefText())})
			briefRepoMS = time.Since(briefBegan).Milliseconds()
			cancel()
			if readErr == nil {
				repo, _ = decode[protocol.WorkerBriefRepo](raw)
			}
		}
		briefFlags = protocol.LintBrief(p.WorkerStartRequest, protocol.BriefLintFacts{Commits: repo.Commits, Sandbox: OSSandboxOf(node.OS)})
		overlapFlags, err := c.store.CheckWorkerBrief(p, pick.Name, repo)
		if err != nil {
			return none, err
		}
		briefFlags = append(briefFlags, overlapFlags...)
		// One line per start for the friction digest: the checks that flagged it.
		c.logf("worker.brief_lint", "project", pick.Name, "flags", len(briefFlags), "checks", protocol.BriefCheckNames(briefFlags))
	}
	var choice protocol.WorkerModelChoice
	var granted model.Granted
	var chosen ChooseResult
	// pickRows is the automatic pick's row for each candidate. It is kept from
	// the first pick, because a launch that fails moves to another candidate
	// without making a new pick.
	var pickRows []protocol.PickCandidate
	var pickQuota *protocol.PickQuota
	var namedOrder []protocol.WorkerModelCandidate
	var namedScores []protocol.ModelScore
	var namedMinimums map[string]float64
	var namedNotes map[string]string
	if automatic {
		difficulty := difficultyUsed
		scores, minimums, running := in.scores, in.minimums, in.running
		if len(in.profiles) == 0 {
			return none, reject("no registered workers qualify for %s; register a profile for %s, or pass model explicitly", difficulty, difficulty)
		} else {
			roster := NewNotStartedRoster()
			candidateReads := &CandidateFacts{}
			candidates, skippedProfiles, resolutionNotes, err := in.candidates(c, candidateReads, roster, node)
			if err != nil {
				return none, err
			}
			// The floor is one of the gate's optional checks: it is not applied
			// here, so the automatic start has one copy of it (decision 0162).
			if len(candidates) == 0 {
				return none, c.refuseWithAlternative(ctx, nodeID, p, notStartedReason(difficulty, roster))
			}
			candidates, familyNote, err := FilterWorkerFamilies(candidates, p.NotFamily, roster)
			if err != nil {
				return none, c.refuseWithAlternative(ctx, nodeID, p, notStartedReason(difficulty, roster))
			}
			var protectionNote string
			var chooseErr error
			chosen, chooseErr = c.Choose(ChooseRequest{
				Purpose:        model.PurposeWorkerAutomatic,
				Node:           node,
				Candidates:     candidates,
				Difficulty:     difficulty,
				D:              protocol.PickerD(p.Assessment, difficulty),
				DifficultyNote: workerDifficultyWhy(p.Assessment, difficulty),
				Scores:         scores,
				Minimums:       minimums,
				Quotas:         quotas,
				Running:        running,
				Protected:      protected,
				Floors:         floors,
				Auth:           candidateReads.authChecks(),
				Persist:        !(len(validate) > 0 && validate[0]),
			})
			choice, protectionNote, err = chosen.Choice, chosen.Note, chooseErr
			if err != nil {
				// The ranker and the gate record why they dropped each
				// candidate, so the roster reports the same decision instead
				// of guessing again.
				for _, lo := range chosen.LeftOut {
					roster.add(lo.Name, lo.Reason, lo.Rank)
				}
				for _, lo := range choice.LeftOut {
					roster.add(lo.Name, lo.Reason, lo.Rank)
				}
				appendGateSkips(roster, chosen.Skips)
				return none, c.refuseWithAlternative(ctx, nodeID, p, notStartedReason(difficulty, roster))
			}
			granted = chosen.Granted
			pickRows = chosen.Pick
			if !(len(validate) > 0 && validate[0]) {
				pickQuota = chosen.QuotaRead(c.now())
			}
			p.Harness, p.Model = choice.Harness, choice.Model
			automaticNote = "(" + WorkerChoiceNote(difficulty, choice, candidates, scores, minimums)
			if note := resolutionNotes[p.Harness+"\x00"+p.Model]; note != "" {
				automaticNote += "; " + note
			}
			if familyNote != "" {
				automaticNote += "; " + familyNote
			}
			if protectionNote != "" {
				automaticNote += "; " + protectionNote
			}
			if len(skippedProfiles) > 0 {
				automaticNote += "; " + strings.Join(skippedProfiles, "; ")
			}
			automaticNote += ")"
		}
	} else if p.Harness == "" {
		order, notes, err := c.WorkerHarnessOrder(node, p.Model, quotas)
		if err != nil {
			return none, err
		}
		namedOrder, namedNotes = order, notes
		p.Harness, p.Model = order[0].Harness, order[0].Model
		state := "sign-in unknown"
		for _, h := range node.Harnesses {
			if h.Name == p.Harness && h.SignedIn == "yes" {
				state = "signed in"
			}
		}
		harnessNote = fmt.Sprintf("selected %s on %s (%s)", p.Harness, node.Hostname, state)
	}
	var hi *protocol.HarnessInfo
	for i := range node.Harnesses {
		if node.Harnesses[i].Name == p.Harness {
			hi = &node.Harnesses[i]
		}
	}
	if hi == nil {
		return none, reject("%s is not installed on %s", p.Harness, node.Hostname)
	}
	lead := workerDifficultyLead(p.Assessment, difficultyUsed)

	var modelNote string
	if automatic {
		modelNote = lead + " -> " + p.Harness + " " + p.Model + " " + automaticNote
	} else {
		if len(namedOrder) == 0 {
			var resolveNote string
			p.Model, resolveNote, err = c.ResolveWorkerModel(node, hi, p.Harness, p.Model, "", quotas, p.Effort)
			if err != nil {
				return none, err
			}
			modelNote = appendModelNote(appendModelNote(lead, harnessNote), resolveNote)
			namedOrder = []protocol.WorkerModelCandidate{{Name: p.Harness, Harness: p.Harness, Model: p.Model, Effort: p.Effort}}
		} else {
			modelNote = appendModelNote(lead, harnessNote)
		}
		// The named route goes through the one gate too (decision 0162). An
		// agent's pick gets the worker checks; the owner's own start turns the
		// floor and the other optional steps off.
		namedScores, namedMinimums = in.scores, in.minimums
		purpose := model.PurposeWorkerNamed
		if protocol.IsOwner(owner.Harness) && !p.FromCTO {
			purpose = model.PurposeOwnerNamed
		}
		named, chooseErr := c.Choose(ChooseRequest{
			Purpose:    purpose,
			Node:       node,
			Candidates: namedOrder,
			Difficulty: difficultyUsed,
			Scores:     namedScores,
			Minimums:   namedMinimums,
			Quotas:     quotas,
			Floors:     floors,
			Protected:  protected,
			OwnerNamed: ownerNamed,
		})
		if chooseErr != nil {
			return none, c.refuseWithAlternative(ctx, nodeID, p, fmt.Sprintf("machine %s: %s", node.Hostname, joinModelNote(skipNotes(named.Skips))))
		}
		granted, chosen = named.Granted, named
		p.Harness, p.Model = named.Choice.Harness, named.Choice.Model
		if note := namedNotes[p.Harness+"\x00"+p.Model]; note != "" {
			modelNote = appendModelNote(modelNote, note)
		}
		modelNote = appendModelNote(modelNote, named.Note)
	}
	if !automatic && len(p.NotFamily) > 0 {
		if _, _, err := FilterWorkerFamilies([]protocol.WorkerModelCandidate{{Harness: p.Harness, Model: p.Model}}, p.NotFamily, nil); err != nil {
			return none, reject("%v", err)
		}
	}
	selected := protocol.ParseModelSelection(p.Harness, "", p.Model, p.Effort)
	p.Provider, p.Effort, p.Model = selected.Provider, selected.Effort, selected.LegacyModel()
	if p.Provider == "" {
		p.Provider = protocol.ModelVendor(p.Harness, selected.Model)
	}
	if p.Harness == "agy" {
		if _, buildErr := selected.Arguments(hi.Models); buildErr != nil {
			return none, reject("%v", buildErr)
		}
	}

	if !automatic {
		_, _, eligible, scored := protocol.WorkerCandidateFit(protocol.WorkerModelCandidate{Model: p.Model, DefaultEffort: hi.ModelDefaultEfforts[p.Model]}, difficultyUsed, namedScores, namedMinimums)
		if scored && !eligible {
			if modelNote != "" {
				modelNote += "; "
			}
			modelNote += "explicit model overrides the max-or-one-level-below eligibility rule"
		}
	}
	if p.Model != "" && protocol.PayPerUseProvider(p.Harness, p.Model, quotas) {
		if modelNote != "" {
			modelNote += "; "
		}
		modelNote += fmt.Sprintf("uses pay-per-use provider (%s)", protocol.ProfileProvider(p.Harness, p.Model))
	}
	if !automatic && IsProtected(p.Harness, p.Model, protected) {
		if modelNote != "" {
			modelNote += "; "
		}
		modelNote += fmt.Sprintf("uses protected provider (%s), saved for your orchestrator", protocol.ProfileProvider(p.Harness, p.Model))
	}
	pickerMS := time.Since(began).Milliseconds()
	track, err := c.TrackNotes(pick.NodeID, p.Harness, p.Model)
	if err != nil {
		return none, err
	}

	target := c.conn(pick.NodeID)
	if target == nil {
		return none, rejectMachineOffline(pick.Hostname)
	}
	// A queued start must retain CTO attribution on the target machine.
	if p.FromCTO {
		capCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		data, err := target(capCtx, "cto.worker_capabilities", nil)
		cancel()
		var caps struct {
			Attribution bool `json:"attribution"`
		}
		if err != nil || json.Unmarshal(data, &caps) != nil || !caps.Attribution {
			return none, reject("machine %s cannot preserve CTO attribution; upgrade its daemon", pick.Hostname)
		}
	}
	// The owner sets the permission level per project (decision 0020).
	perms, err := c.deps.WorkerPermissions(pick.NodeID, pick.Name)
	if err != nil {
		return none, err
	}
	if len(validate) > 0 && validate[0] {
		return protocol.WorkerStartAnswer{NodeID: pick.NodeID, Hostname: pick.Hostname, Project: pick.Name, Path: pick.Path,
			Harness: p.Harness, Model: p.Model, Provider: p.Provider, Effort: p.Effort, ModelNote: modelNote, Why: choice.Why, BriefFlags: briefFlags}, nil
	}
	if wait, err := c.shouldQueueWorker(ctx, cands); err != nil {
		return none, err
	} else if wait {
		return c.EnqueueWorker(ctx, nodeID, queuedRequest)
	}
	cctx, cancel := context.WithTimeout(ctx, launchWait)
	defer cancel()
	// The gateway tracks the start before the machine begins it, so a report
	// that arrives at once finds it. A start that waited keeps its queue ID, so
	// the caller's daemon can tell which of its starts this is.
	startRef := protocol.NewID("q")
	if replay {
		startRef = queued.id
	}
	if err := c.store.TrackWorkerStartDone(startRef, pick.NodeID, p.Owner, pick.Name, p.Harness, perms, p.Done); err != nil {
		return none, err
	}
	c.setStartTitle(startRef, startTitle(p))
	// A machine that cannot run an automatic pick sends the start back to the
	// queue, so what was asked is kept.
	if automatic {
		if err := c.store.KeepStartRequest(startRef, queuedRequest); err != nil {
			return none, err
		}
	}
	defer c.launching(ctx, pick.NodeID)()
	// The machine records the assessment it gets here when the worker runs.
	launchAssessment := p.Assessment
	if launchAssessment != nil {
		copied := *launchAssessment
		copied.PickerNote = modelNote
		copied.PickRows = pickRows
		copied.PickQuota = pickQuota
		launchAssessment = &copied
	}
	launchBegan := time.Now()
	var raw []byte
	for {
		raw, err = launchWorker(cctx, target, granted, protocol.WorkerLaunch{StartRef: startRef, NoticeID: p.NoticeID, NoticeReceipt: p.NoticeReceipt, BriefFlags: briefFlags, Project: pick.Name, Path: pick.Path,
			Harness: p.Harness, Model: p.Model, Provider: p.Provider, Effort: p.Effort, Owner: p.Owner, OwnerName: c.deps.DisplayName(p.Owner), Task: p.BriefText(), Title: p.Title, Isolation: p.Isolation, Base: p.Base, Permissions: perms, FromCTO: p.FromCTO, Automatic: automatic,
			DifficultyAsked: difficultyAsked, DifficultyUsed: difficultyUsed, Assessment: launchAssessment, AutoContinue: p.AutoContinue, MCPServers: p.MCPServers, Fixes: p.Fixes,
			Why: choice.Why, NotFamily: p.NotFamily})
		if err == nil || errors.Is(err, ErrNodeGone) || errors.Is(err, context.DeadlineExceeded) {
			break
		}
		// The machine refused this model. The gate names the next candidate in
		// the same list, so the start does not lose its work to one provider
		// (decision 0162).
		if protocol.ModelUnavailable(err.Error()) {
			c.store.MarkModelUnavailable(pick.NodeID, p.Harness, p.Model, err.Error())
		}
		next, ok := chosen.Next()
		if !ok {
			break
		}
		failed := p.Harness + " " + p.Model
		chosen, choice, granted = next, next.Choice, next.Granted
		selected := protocol.ParseModelSelection(choice.Harness, choice.Provider, choice.Model, choice.Effort)
		p.Harness = choice.Harness
		p.Provider, p.Effort, p.Model = selected.Provider, selected.Effort, selected.LegacyModel()
		if p.Provider == "" {
			p.Provider = protocol.ModelVendor(p.Harness, selected.Model)
		}
		modelNote = appendModelNote(modelNote, fmt.Sprintf("launch failed on %s: %v; tried %s %s", failed, err, p.Harness, p.Model))
		if launchAssessment != nil {
			copied := *launchAssessment
			copied.PickerNote = modelNote
			launchAssessment = &copied
		}
	}
	if err != nil {
		// The target daemon's refusal (its limit, its checks) is a rule, not a fault.
		if errors.Is(err, ErrNodeGone) || errors.Is(err, context.DeadlineExceeded) {
			_ = c.store.MarkStartUnknown(pick.NodeID, startRef)
			return none, reject("machine %s did not start the worker: %v", pick.Hostname, err)
		}
		c.Abandon(pick.NodeID, startRef)
		return none, reject("machine %s refused the worker: %v", pick.Hostname, err)
	}
	phases := fmt.Sprintf("picker=%d brief_repo=%d launch=%d", pickerMS, briefRepoMS, time.Since(launchBegan).Milliseconds())
	launched, err := decode[protocol.WorkerLaunched](raw)
	if err == nil && launched.NoRoom {
		c.untrack(pick.NodeID, startRef)
		return c.EnqueueWorker(ctx, nodeID, queuedRequest)
	}
	if err == nil && launched.SessionID != "" {
		if serr := c.store.StartSession(pick.NodeID, startRef, launched.SessionID); serr != nil {
			c.logf("error", "where", "start session", "err", serr)
		}
	}
	if err == nil && launched.SessionID != "" && !launched.Starting && !launched.Queued {
		// A worker that is running when the machine answers has started.
		if cerr := c.store.CloseStart(pick.NodeID, startRef, launched.SessionID); cerr != nil {
			c.logf("error", "where", "close start", "err", cerr)
		}
	}
	if err != nil || (launched.SessionID == "" && !launched.Queued) {
		// Nothing began: the caller is told, and the start ends here.
		c.Abandon(pick.NodeID, startRef)
	}
	if err == nil && launched.Queued && launched.QueueID != "" {
		c.event("worker.queued", pick.NodeID, p.Owner, "",
			strings.TrimPrefix(c.deps.Pairs("project", pick.Name, "harness", p.Harness, "model", p.Model, "owner", p.Owner,
				"queue", launched.QueueID, "position", fmt.Sprint(launched.Position)), " "))
		c.logf("worker.queued", "node", pick.NodeID, "host", pick.Hostname, "queue", launched.QueueID,
			"project", pick.Name, "harness", p.Harness, "model", p.Model, "owner", p.Owner, "position", launched.Position,
			"reason", launched.Reason)
		return protocol.WorkerStartAnswer{NodeID: pick.NodeID, Hostname: pick.Hostname, Project: pick.Name, Path: pick.Path,
			Harness: p.Harness, Model: p.Model, Provider: p.Provider, Effort: p.Effort, ModelNote: modelNote, Why: choice.Why, Title: p.Title, Queued: true, QueueID: launched.QueueID,
			Position: launched.Position, Reason: launched.Reason, MachineNote: machineNote, Permissions: perms, Base: p.Base,
			Track: track, Phases: phases, BriefFlags: briefFlags}, nil
	}
	if err != nil || launched.SessionID == "" {
		return none, reject("machine %s answered without a session", pick.Hostname)
	}
	c.recordWorkerPickerNote(p.Assessment, launched.SessionID, modelNote, pickRows, pickQuota)
	if automatic {
		dVal := protocol.PickerD(p.Assessment, difficultyUsed)
		c.logf("worker.pick", "session", launched.SessionID, "level", difficultyUsed, "d", fmt.Sprintf("%.2f", dVal), "chosen", p.Harness+" "+p.Model, "reason", choice.Why)
		c.logf("worker.pick_detail", "session", launched.SessionID, "note", modelNote)
	}
	event := "worker.started"
	if launched.Starting {
		event = "worker.starting"
	}
	c.event(event, pick.NodeID, launched.SessionID, "",
		strings.TrimPrefix(c.deps.Pairs("project", pick.Name, "harness", p.Harness, "model", p.Model, "owner", p.Owner,
			"isolation", p.Isolation, "branch", launched.Branch), " "))
	judgeMS := int64(0)
	if p.Assessment != nil {
		judgeMS = p.Assessment.ElapsedMS
	}
	c.logf(event, "node", pick.NodeID, "host", pick.Hostname, "session", launched.SessionID,
		"worker", launched.WorkerID, "project", pick.Name, "path", pick.Path, "harness", p.Harness, "model", p.Model,
		"owner", p.Owner, "from_node", nodeID, "isolation", p.Isolation, "permissions", perms, "worktree", launched.Worktree, "branch", launched.Branch,
		"judge_ms", judgeMS, "brief_repo_ms", briefRepoMS, "picker_ms", pickerMS, "launch_ms", time.Since(launchBegan).Milliseconds())
	return protocol.WorkerStartAnswer{StartRef: startRef, Starting: launched.Starting, SessionID: launched.SessionID, NodeID: pick.NodeID, Hostname: pick.Hostname,
		Project: pick.Name, Path: pick.Path, Harness: p.Harness, Model: p.Model, Provider: p.Provider, Effort: p.Effort, ModelNote: modelNote, Why: choice.Why, Title: p.Title,
		Worktree: launched.Worktree, Branch: launched.Branch, Base: p.Base, ProjectRules: launched.ProjectRules, MachineNote: machineNote, Permissions: perms,
		OSSandbox: launched.OSSandbox, Track: track, Phases: phases, BriefFlags: briefFlags}, nil
}

// refuseWithAlternative refuses a start for want of a provider's allowance or
// a usable candidate. When the caller named the model or the harness, the
// refusal also says which choice the picker would make without that
// restriction, so the caller can start again at once.
func (c *Coordinator) refuseWithAlternative(ctx context.Context, nodeID string, p protocol.WorkerStartFrame, reason string) error {
	if p.Harness != "" || (p.Model != "" && !strings.EqualFold(p.Model, "auto")) {
		if alt := c.alternativeChoice(ctx, nodeID, p); alt != "" {
			reason += "; try " + alt
		}
	}
	return reject("%s", reason)
}

// alternativeChoice is the harness and model the picker chooses for the same
// start when the caller's harness and model are left out. It checks only; it
// starts nothing. It is empty when the picker has no choice either.
func (c *Coordinator) alternativeChoice(ctx context.Context, nodeID string, p protocol.WorkerStartFrame) string {
	q := p
	q.Harness, q.Model, q.Provider, q.Effort = "", "", "", ""
	q.Precheck, q.Continue = false, ""
	ans, err := c.Start(ctx, nodeID, q, true)
	if err != nil || ans.Harness == "" || ans.Model == "" {
		return ""
	}
	return ans.Harness + " " + ans.Model
}

// ownerNamedModel tells whether the owner named the start's model himself: on
// his own command line or TUI, or in his words, which the caller's daemon
// found (owner_selected). A model he paused runs then (decision 0188).
func (c *Coordinator) ownerNamedModel(p protocol.WorkerStartFrame, owner protocol.AgentView) bool {
	return modelNamed(p.Model) && ownerSaid(p, owner)
}

// sameGrant reports whether a grant is for this harness and model.
func sameGrant(granted model.Granted, harness, model string) bool {
	if granted.IsZero() {
		return false
	}
	c := granted.Candidate()
	return c.Harness == harness && c.Model == model
}

// launchWorker sends the one launch frame for a start. It takes the gate's
// Granted and refuses a frame that names another model, so no route can launch
// a model the gate did not allow (decision 0162).
func launchWorker(cctx context.Context, target NodeCall, granted model.Granted, launch protocol.WorkerLaunch) ([]byte, error) {
	if granted.IsZero() {
		return nil, fmt.Errorf("no model was granted for this start")
	}
	c := granted.Candidate()
	if c.Harness != launch.Harness || c.Model != launch.Model {
		return nil, fmt.Errorf("the launch names %s %s, but the gate granted %s %s", launch.Harness, launch.Model, c.Harness, c.Model)
	}
	return target(cctx, "worker.launch", launch)
}

// recordWorkerPickerNote stores the start's judge result and the picker's
// explanation for the model under the new session. The machine's daemon sends
// the same result later; the run id makes that write a no-op, and the store
// keeps the note when the machine's write lands first.
func (c *Coordinator) recordWorkerPickerNote(a *protocol.WorkerAssessment, sessionID, note string, rows []protocol.PickCandidate, quota *protocol.PickQuota) {
	if a == nil || a.RunID == "" || sessionID == "" {
		return
	}
	copied := *a
	copied.SessionID = sessionID
	copied.PickerNote = note
	copied.PickRows = rows
	copied.PickQuota = quota
	if err := c.store.RecordWorkerStartAssessment(copied); err != nil {
		c.logf("error", "where", "worker picker note", "session", sessionID, "err", err)
	}
}

// MostHeadroom picks, among the machines that hold the project, the one for a
// new worker. A machine with room beats one without. Among those, the one with
// the fewest workers wins: the running workers in its last load report, plus
// the starts the gateway handed it since. Free headroom breaks a
// tie. A start that names no harness may run any harness, so every launcher
// that has one is a candidate; a named harness keeps only the machines that
// have it. A machine without a fresh load report is left out: it cannot say
// how much room it has. missing says no machine that could run it has a fresh
// report, so the start waits at the gateway. The note says why the machine won.
func (c *Coordinator) MostHeadroom(cands []protocol.ProjectView, nodeByID func(string) *protocol.NodeView, harness string) (keep []protocol.ProjectView, note string, missing bool) {
	have := c.nodeLoads()
	type scored struct {
		view   protocol.ProjectView
		load   protocol.WorkerLoad
		handed int
	}
	var ok []scored
	seen := map[string]bool{}
	for _, v := range cands {
		if seen[v.NodeID] {
			continue
		}
		n := nodeByID(v.NodeID)
		if n == nil || !n.Online || n.Launch == nil || !*n.Launch {
			continue
		}
		has := len(n.Harnesses) > 0
		if harness != "" {
			has = false
			for _, h := range n.Harnesses {
				if h.Name == harness {
					has = true
				}
			}
		}
		if !has {
			continue
		}
		seen[v.NodeID] = true
		e, fresh := have[v.NodeID]
		if !fresh || !e.RoomKnown {
			missing = true
			continue
		}
		ok = append(ok, scored{v, e.Load, max(e.Handed, c.nodeInFlight(v.NodeID))})
	}
	if len(ok) == 0 {
		// No machine can say, so the start waits for a report.
		return nil, "", missing
	}
	// workers counts what the machine will run: running and handed out.
	workers := func(s scored) int { return s.load.Running + s.handed }
	sort.SliceStable(ok, func(i, j int) bool {
		a, b := ok[i], ok[j]
		if (a.load.Room == protocol.RoomOK) != (b.load.Room == protocol.RoomOK) {
			return a.load.Room == protocol.RoomOK
		}
		if workers(a) != workers(b) {
			return workers(a) < workers(b)
		}
		return a.load.Headroom > b.load.Headroom
	})
	best := ok[0]
	if len(ok) == 1 {
		return []protocol.ProjectView{best.view}, fmt.Sprintf("picked %s: only machine with a fresh load report", best.view.Hostname), false
	}
	parts := []string{machineWorkers(best.view.Hostname, best.load, best.handed)}
	for _, o := range ok[1:] {
		parts = append(parts, machineWorkers(o.view.Hostname, o.load, o.handed))
	}
	note = fmt.Sprintf("picked %s: fewest workers (%s)", best.view.Hostname, strings.Join(parts, "; "))
	return []protocol.ProjectView{best.view}, note, false
}

// machineWorkers words one machine for the note: its running workers, the
// starts on the way, and its room when it has none.
func machineWorkers(host string, l protocol.WorkerLoad, handed int) string {
	s := fmt.Sprintf("%s %d running", host, l.Running)
	if handed > 0 {
		s += fmt.Sprintf(", %d starting", handed)
	}
	if l.Room != protocol.RoomOK {
		s += ", " + roomWord(l)
	}
	return s
}

func roomWord(l protocol.WorkerLoad) string {
	if l.Room == protocol.RoomOK {
		return fmt.Sprintf("room ok, %.0f%% free", max(l.Headroom, 0)*100)
	}
	return "room: " + l.Room
}

// launching counts a start handed to a machine until the returned call, and
// lets the queue drain go on to the next waiting start.
func (c *Coordinator) launching(ctx context.Context, nodeID string) (landed func()) {
	landed = c.launchSlot(nodeID)
	if a, ok := ctx.Value(workerQueueKey{}).(*workerQueueAttempt); ok && a.began != nil {
		a.began()
	}
	return landed
}

// untrack forgets a start the machine had no room for: it never began, and it
// waits under the queue now.
func (c *Coordinator) untrack(nodeID, ref string) {
	if err := c.store.UntrackStart(nodeID, ref); err != nil {
		c.logf("error", "where", "untrack start", "err", err)
	}
}

// Abandon ends a start that will never be a worker and logs a storage error.
func (c *Coordinator) Abandon(nodeID, ref string) {
	if err := c.store.AbandonStart(nodeID, ref); err != nil {
		c.logf("error", "where", "abandon start", "err", err)
	}
}

// StartFrame serves "worker.start": the start, the record of a refusal and
// the defect it says it fixes.
func (c *Coordinator) StartFrame(ctx context.Context, nodeID string, p protocol.WorkerStartFrame) (protocol.WorkerStartAnswer, error) {
	p.Resume, p.After = false, ""
	if err := protocol.ValidFixes(p.Fixes, p.FixesSeverity); err != nil {
		return protocol.WorkerStartAnswer{}, reject("%v", err)
	}
	out, err := c.Start(ctx, nodeID, p)
	var rj Rejection
	if errors.As(err, &rj) {
		c.workerRefused(nodeID, p.Owner, p, string(rj))
	}
	if err == nil && p.Fixes != "" {
		// The start says it fixes a shipped change: agent-net records the
		// defect on that change's worker. A problem here never fails the
		// start that already happened.
		if _, ferr := c.store.RecordFixDefect(p.Fixes, p.FixesSeverity); ferr != nil {
			c.logf("worker.start fixes %s: %v", p.Fixes, ferr)
		}
	}
	return out, err
}

// PrecheckFrame serves "worker.precheck": the checks of a start that need no
// judge: project, machine, harness, the named model and its provider's
// allowance. Nothing starts.
func (c *Coordinator) PrecheckFrame(ctx context.Context, nodeID string, p protocol.WorkerStartFrame) (protocol.WorkerStartAnswer, error) {
	p.Precheck, p.Resume, p.After = true, false, ""
	out, err := c.Start(ctx, nodeID, p, true)
	var rj Rejection
	if errors.As(err, &rj) {
		c.workerRefused(nodeID, p.Owner, p, string(rj))
	}
	return out, err
}

func (c *Coordinator) nodeLoads() map[string]NodeLoad {
	if c.deps.NodeLoads == nil {
		return nil
	}
	return c.deps.NodeLoads(c.now())
}

func (c *Coordinator) nodeInFlight(nodeID string) int {
	if c.deps.NodeInFlight == nil {
		return 0
	}
	return c.deps.NodeInFlight(nodeID)
}

func (c *Coordinator) launchSlot(nodeID string) func() {
	if c.deps.LaunchSlot == nil {
		return func() {}
	}
	return c.deps.LaunchSlot(nodeID)
}
