package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

var errUnsupportedStartHarness = errors.New("session_start supports only Claude, OpenCode, Codex, Pi and Antigravity sessions")

// sessionStart starts an owner session on this machine, or relays the request
// to the machine that holds the project. See docs/design/start-sessions.md,
// build plan part 8.
func (d *Daemon) sessionStart(ctx context.Context, p protocol.SessionStartRequest) (protocol.StartedSession, error) {
	p.Project = strings.TrimSpace(p.Project)
	p.Path = strings.TrimSpace(p.Path)
	p.NodeID = strings.TrimSpace(p.NodeID)
	// Only this daemon says who asked (relaySessionStart).
	p.Requester = ""
	if err := validateCloneStart(p); err != nil {
		return protocol.StartedSession{}, err
	}
	if err := validateRoleStartOptions(ctx, p); err != nil {
		return protocol.StartedSession{}, err
	}
	if p.Project == "" && p.Path == "" {
		return protocol.StartedSession{}, errors.New("session_start needs project or path")
	}
	if p.Harness == "" {
		p.Harness = "claude"
	}
	if d.sessionHarness(p.Harness) == nil {
		return protocol.StartedSession{}, errUnsupportedStartHarness
	}
	// yolo is the harness's own permission skip. Codex already resumes with
	// its bypass flag, so it is ignored there; the other harnesses have no
	// skip to add, and a start must say so instead of pretending.
	if yoloWanted(p.Yolo) && !yoloHarness(p.Harness) && p.Harness != "codex" {
		return protocol.StartedSession{}, errors.New("yolo applies to agy and Claude sessions only")
	}
	if len(p.FirstMessage) > protocol.MaxBodyBytes {
		return protocol.StartedSession{}, errors.New("first_message is too long")
	}
	// The daemon that takes the request says who wrote the first message.
	// Every start here that does not carry the owner's words comes from the
	// CTO: its tools, an approved proposal, or a role agent-net starts for it
	// (a merger). That text goes out from the CTO's session.
	p.FirstMessageFrom, p.FirstMessageWriter, p.FirstMessageWriterCTO, p.FirstMessageID = "", "", false, ""
	if p.FirstMessage != "" && !p.FirstMessageByOwner {
		p.FirstMessageFrom = d.ctoSessionID()
	}
	if p.MCPServers != "" {
		if p.MCPServers != protocol.MCPApprove && p.MCPServers != protocol.MCPDisable {
			return protocol.StartedSession{}, fmt.Errorf("mcp_servers must be %q or %q", protocol.MCPApprove, protocol.MCPDisable)
		}
		if p.Harness != "claude" {
			return protocol.StartedSession{}, errors.New("mcp_servers applies to Claude Code sessions only")
		}
	}
	target, err := d.sessionStartMachine(ctx, p)
	if err != nil {
		return protocol.StartedSession{}, err
	}
	if target != "" {
		if option := localOnlyStartOption(p); option != "" {
			return protocol.StartedSession{}, fmt.Errorf("%s cannot be relayed to another machine", option)
		}
		// Older gateways ignore unknown start fields. Require the selection API
		// before allowing a relay to carry the requested identity.
		if p.AgentID != "" {
			if err := d.reserveStartAgent(ctx, p.Harness, "", p.AgentID); err != nil {
				return protocol.StartedSession{}, err
			}
		}
		return d.relaySessionStart(ctx, p, target)
	}
	return d.sessionStartLocal(ctx, p)
}

// decodeReply decodes what d.call answered. The call stays at each caller,
// where the lock check (B12) can see it.
func decodeReply[T any](raw json.RawMessage, err error) (out T, _ error) {
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	return out, err
}

// agentView reads one session from the gateway.
func (d *Daemon) agentView(ctx context.Context, id string) (protocol.AgentView, error) {
	result, err := decodeReply[struct {
		Agent protocol.AgentView `json:"agent"`
	}](d.call(ctx, "query.agent", protocol.QueryAgent{SessionID: id}))
	return result.Agent, err
}

// sessionNameOr is the session's agent-net name, with a fallback for a session
// the gateway cannot name. The gateway owns names (decision 0024): this daemon
// knows only the harness title it discovered, and that title stays behind a
// rename.
func (d *Daemon) sessionNameOr(ctx context.Context, id, fallback string) string {
	if id != "" {
		if view, err := d.agentView(ctx, id); err == nil && view.Profile.Name != "" {
			return view.Profile.Name
		}
	}
	return fallback
}

// sessionStartMachine picks the machine that runs the start. Empty means this
// machine. An explicit NodeID is trusted; the target checks the project.
func (d *Daemon) sessionStartMachine(ctx context.Context, p protocol.SessionStartRequest) (string, error) {
	if p.NodeID != "" && !d.namesThisMachine(p.NodeID) {
		return p.NodeID, nil
	}
	if p.Path != "" {
		// A typed path belongs to this machine unless the request names
		// another one with NodeID.
		return "", nil
	}
	raw, err := d.call(ctx, "query.projects", protocol.QueryProjects{})
	if err != nil {
		return "", err
	}
	var projects protocol.ProjectsResult
	if err := json.Unmarshal(raw, &projects); err != nil {
		return "", err
	}
	var local bool
	remote := map[string]bool{}
	for _, project := range projects.Projects {
		hit := project.Name == p.Project || project.Path == p.Project
		if !hit {
			continue
		}
		if project.NodeID == d.cfg.NodeID {
			local = true
			continue
		}
		remote[project.NodeID] = true
	}
	if local || p.NodeID != "" {
		return "", nil
	}
	switch len(remote) {
	case 0:
		return "", errors.New("project is not known on this machine or another one")
	case 1:
		for node := range remote {
			return node, nil
		}
	}
	return "", errors.New("project is on more than one machine: use name@machine")
}

// namesThisMachine says a machine name names this machine. A start may name the
// node ID, the host name the daemon reports, or the name the gateway shows,
// which the owner may have set and which the CTO's tools use. A start that
// names this machine must run here: relayed through the gateway to itself, a
// Codex start keeps no record for its first message to wait on.
func (d *Daemon) namesThisMachine(name string) bool {
	return name == d.cfg.NodeID || strings.EqualFold(name, d.cfg.Hostname) || strings.EqualFold(name, d.hostName())
}

func validateCloneStart(p protocol.SessionStartRequest) error {
	if p.Remote == "" {
		return nil
	}
	if !p.CTOProposal || !p.Create || p.Path == "" {
		return errors.New("remote requires an approved project create")
	}
	return validateProjectRemote(p.Remote)
}

// sessionStartLocal starts the session on this machine.
func (d *Daemon) sessionStartLocal(ctx context.Context, p protocol.SessionStartRequest) (result protocol.StartedSession, startErr error) {
	if p.Yolo != nil && ctoActor(ctx) == "" {
		return protocol.StartedSession{}, errors.New("yolo is only set by the CTO's session_change")
	}
	if err := validateCloneStart(p); err != nil {
		return protocol.StartedSession{}, err
	}
	if err := validateRoleStartOptions(ctx, p); err != nil {
		return protocol.StartedSession{}, err
	}
	if p.AgentID != "" {
		if err := d.reserveStartAgent(ctx, p.Harness, "", p.AgentID); err != nil {
			return protocol.StartedSession{}, err
		}
	}
	bin, err := d.harnessBinary(p.Harness)
	if err != nil {
		return protocol.StartedSession{}, err
	}
	// A relayed start comes straight here, without the check of sessionStart.
	h := d.sessionHarness(p.Harness)
	if h == nil {
		return protocol.StartedSession{}, errUnsupportedStartHarness
	}
	var found *protocol.ProjectView
	// startPath is the folder the session starts in when p.Path is set.
	// found.Path stays the project's main checkout for registration, merger
	// folders and new owner worktrees.
	startPath := ""
	// created says agent-net made the typed folder on this request.
	created := false
	if p.Path != "" {
		path, err := cleanOwnerPath(p.Path)
		if err != nil {
			return protocol.StartedSession{}, err
		}
		info, statErr := os.Stat(path)
		_, linkErr := os.Lstat(path)
		if p.CTOProposal && p.Create && linkErr == nil {
			return protocol.StartedSession{}, fmt.Errorf("%s already exists; choose another name or ask to register it", p.Path)
		}
		switch {
		case errors.Is(statErr, os.ErrNotExist):
			if !p.Create {
				return protocol.StartedSession{ID: protocol.NewID("start"), Status: "needs_create",
					NodeID: d.cfg.NodeID, Hostname: d.hostName(), Harness: p.Harness,
					Project: filepath.Base(path), Path: path, Model: p.Model, StartedAt: time.Now().Unix()}, nil
			}
			if p.Remote != "" {
				if err := d.cloneOwnerProject(ctx, p.Remote, path); err != nil {
					return protocol.StartedSession{}, err
				}
			} else if err := createOwnerFolder(ctx, path); err != nil {
				return protocol.StartedSession{}, err
			}
			created = true
		case statErr != nil:
			return protocol.StartedSession{}, statErr
		case !info.IsDir():
			return protocol.StartedSession{}, errors.New("the path is not a folder")
		}
		projectPath, projectName, err := d.ownerPathProject(ctx, path, p.Harness, created)
		if err != nil {
			return protocol.StartedSession{}, err
		}
		found = &protocol.ProjectView{Name: projectName, Path: projectPath}
		startPath = path
	} else {
		raw, err := d.call(ctx, "query.projects", protocol.QueryProjects{})
		if err != nil {
			return protocol.StartedSession{}, err
		}
		var projects protocol.ProjectsResult
		if err = json.Unmarshal(raw, &projects); err != nil {
			return protocol.StartedSession{}, err
		}
		for _, project := range projects.Projects {
			if project.NodeID == d.cfg.NodeID && (project.Name == p.Project || project.Path == p.Project) {
				if found != nil {
					return protocol.StartedSession{}, errors.New("project is ambiguous: use its local path")
				}
				copy := project
				found = &copy
			}
		}
		if found == nil {
			return protocol.StartedSession{}, errors.New("project is not known on this machine")
		}
	}
	info, err := os.Stat(found.Path)
	if err != nil {
		return protocol.StartedSession{}, err
	}
	if !info.IsDir() {
		return protocol.StartedSession{}, errors.New("project path is not a folder")
	}
	startRef := protocol.NewID("start")
	reserved, launched := false, false
	if !p.Merger {
		admission, err := d.repoStartReservation(ctx, protocol.RepoStartReservation{Owner: d.ownerSessionID(), Ref: startRef, Project: found.Name, Harness: p.Harness})
		if err != nil {
			return protocol.StartedSession{}, err
		}
		if admission.Status == "failed" {
			return protocol.StartedSession{ID: startRef, Status: "failed", Project: found.Name, Error: admission.Error, SuggestedChange: admission.SuggestedChange}, nil
		}
		reserved = admission.Reserved
	}
	defer func() {
		if reserved && (!launched || startErr != nil || result.Status == "failed") {
			d.releaseRepoStart(protocol.StartedSession{ID: startRef, Project: found.Name, Harness: p.Harness, LimitReserved: true})
		}
	}()
	sessionPath, branch := found.Path, ""
	if p.Merger {
		dir, err := d.mergerFolder(ctx, found.Path, found.Name)
		if err != nil {
			return protocol.StartedSession{}, err
		}
		sessionPath = dir
	} else if p.Folder == protocol.FolderWorktree {
		if p.CTOProposal {
			if err := checkOwnerHome(ownerWorktreeRoot(found.Path)); err != nil {
				return protocol.StartedSession{}, err
			}
		}
		dir, name, _, err := d.createOwnerWorktreeChecked(ctx, found.Path, found.Name, p.Branch, p.CTOProposal)
		if err != nil {
			return protocol.StartedSession{}, err
		}
		sessionPath, branch = dir, name
	} else {
		if startPath != "" {
			sessionPath = startPath
		}
		branch, _ = gitOut(ctx, sessionPath, "branch", "--show-current")
	}
	var prep sessionStartPrepResult
	if preparer, ok := h.(sessionStartPreparer); ok {
		prep, err = preparer.prepareStart(ctx, d, sessionStartPrepInput{p: p, project: *found, sessionPath: sessionPath, branch: branch, created: created})
		if err != nil {
			return protocol.StartedSession{}, err
		}
		if prep.early != nil {
			return *prep.early, nil
		}
	}
	r := protocol.StartedSession{
		MCPChoice:     prep.mcpChoice,
		Requester:     startRequester(ctx),
		Actor:         ctoActor(ctx),
		AgentID:       p.AgentID,
		StartName:     strings.TrimSpace(p.Name),
		Background:    prep.background,
		ID:            startRef,
		LimitReserved: reserved,
		MCPProfile:    p.MCPProfile,
		AutoMemoryOff: p.AutoMemoryOff,
		FullPower:     p.FullPower,
		InitialPrompt: p.InitialPrompt,
		RoleSkills:    p.RoleSkills,
		Yolo:          yoloWanted(p.Yolo),
		Status:        "starting",
		NodeID:        d.cfg.NodeID,
		Hostname:      d.hostName(),
		Harness:       p.Harness,
		Project:       found.Name,
		Path:          sessionPath,
		Branch:        branch,
		Model:         p.Model,
		StartedAt:     time.Now().Unix(),
	}
	defer func() {
		if startErr != nil || result.Status == "failed" {
			d.failStartAgent(r)
		}
	}()
	if p.Merger {
		r.Type = "merger"
	}
	launched = true
	remoteOwner, _ := ctx.Value(ctoRelayedStartKey{}).(bool)
	return h.start(ctx, d, sessionStartInput{p: p, r: r, bin: bin, first: firstMessageOf(p),
		notify: p.CTOProposal && !remoteOwner, relayed: remoteOwner, created: created})
}

// relaySessionStart asks the gateway to start the session on another machine.
func (d *Daemon) relaySessionStart(ctx context.Context, p protocol.SessionStartRequest, target string) (protocol.StartedSession, error) {
	owner := d.ownerSessionID()
	if owner == "" {
		return protocol.StartedSession{}, errors.New("the owner session is not registered yet (is the gateway reachable?)")
	}
	p.Requester = startRequester(ctx)
	socket, pane := p.HerdrSocket, p.HerdrPaneID
	p.HerdrSocket, p.HerdrPaneID = "", ""
	// The other machine cannot send as a session of this one, and never sends
	// as the owner what the owner did not write. A first message that goes as
	// a message, with a writer here, stays here and goes out once the session
	// is up.
	var later startFirstMessage
	if p.FirstMessage != "" && !p.FirstMessageByOwner && p.FirstMessageFrom != "" {
		if firstMessageIsPrompt(p) {
			// The machine that runs the start labels the prompt with its writer.
			p.FirstMessageWriter, p.FirstMessageWriterCTO = p.FirstMessageFrom, p.FirstMessageFrom == d.ctoSessionID()
			// agy's prompt names a message ID to reply to, and only this
			// machine can store a message from the writer.
			if p.Harness == "agy" {
				p.FirstMessageID = protocol.NewID("m")
				later = firstMessageOf(p)
			}
		} else {
			later, p.FirstMessage = firstMessageOf(p), ""
		}
	}
	p.HerdrClient = !p.CTOProposal && !p.Merger && d.herdrBinary("") != ""
	frame := protocol.SessionStartRelay{Owner: owner, NodeID: target, SessionStartRequest: p}
	typ := protocol.FrameSessionStart
	if p.CTOProposal {
		typ = protocol.FrameSessionProposalStart
		if p.Remote != "" {
			typ = protocol.FrameSessionProposalClone
		}
	}
	res, err := decodeReply[protocol.StartedSession](d.call(ctx, typ, frame))
	if err != nil {
		return protocol.StartedSession{}, err
	}
	d.rememberRelayedStart(res.ID, firstNonEmpty(res.NodeID, target), socket, pane)
	if later.Text != "" && (res.Status == "starting" || res.Status == "started") {
		d.sendRelayedFirstMessage(res, firstNonEmpty(res.NodeID, target), later)
	}
	res = d.remoteStartResult(ctx, res, socket, pane)
	remoteOwner, _ := ctx.Value(ctoRelayedStartKey{}).(bool)
	if p.CTOProposal && !p.Merger && !remoteOwner && res.Status == "starting" {
		d.watchApprovedSessionStart(ctx, res.ID)
	} else if p.CTOProposal && !p.Merger && !remoteOwner && res.Status == "started" {
		d.notifySessionStart(res)
	}
	return res, nil
}

// An approved remote start must be opened even when no form is polling it.
func (d *Daemon) watchApprovedSessionStart(approval context.Context, id string) {
	requester := startRequester(approval)
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		ctx, cancel := context.WithTimeout(d.ctoCtx, d.workerSettings("").StartTimeout)
		defer cancel()
		ticker := time.NewTicker(150 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				result, err := d.sessionStartGet(ctx, id)
				if err != nil || result.Status != "starting" {
					// The machine that runs the start logs and records a failure.
					// This machine only tells the owner, as for a successful start.
					if err == nil && result.Status == "started" {
						d.notifySessionStart(result)
					} else if err == nil && result.Status == "failed" {
						d.notifySessionStartFailed(result)
						d.notifyRequesterStartFailed(requester, result)
					}
					return
				}
			}
		}
	}()
}

// remoteStartResult fills the fields that only the owner's machine can know:
// the other machine's host name, the ssh note, and a remote Codex plan.
func (d *Daemon) remoteStartResult(ctx context.Context, res protocol.StartedSession, socket, pane string) protocol.StartedSession {
	if res.Background || res.Type == "merger" {
		res.EnterPlan = nil
		res.EnterNote = "Enter opens it."
		return res
	}
	if res.NodeID == "" || res.NodeID == d.cfg.NodeID {
		return res
	}
	res.Hostname = firstNonEmpty(res.Hostname, res.NodeID)
	// The login user of the machine that holds the session, for the ssh target
	// in the note. Older daemons send none. A plan may carry it too.
	remoteUser := res.User
	if res.EnterPlan != nil {
		remoteUser = firstNonEmpty(remoteUser, res.EnterPlan.User)
	}
	if res.SessionID != "" && d.herdrBinary("") != "" && (res.EnterPlan == nil || !res.EnterPlan.OpenedHerdr) {
		if plan, err := d.enterPlan(ctx, protocol.EnterRequest{SessionID: res.SessionID, HerdrSocket: socket, HerdrPaneID: pane}); err == nil && (plan.OpenedHerdr || len(plan.Argv) > 0) {
			res.EnterPlan = &plan
			res.EnterNote = "Enter opens it."
			return res
		}
	}
	if res.EnterPlan != nil && res.EnterPlan.OpenedHerdr {
		// The other machine runs the session in its own agent-net herdr
		// (a Pi session): nothing runs here until Enter.
		plan := protocol.EnterPlan{Host: res.Hostname, Note: cleanLine(res.EnterPlan.Note), OpenedHerdr: true}
		res.EnterPlan = &plan
	} else if res.EnterPlan != nil {
		plan := d.viewPlan("", res.Project, false, d.wrapRemoteEnter(res.Hostname, *res.EnterPlan))
		res.EnterPlan = &plan
	}
	res.EnterNote = d.remoteEnterNote(res.Hostname, remoteUser)
	if d.herdrBinary("") == "" {
		res.EnterNote += " " + herdrInstallNote
	}
	return res
}

func (d *Daemon) rememberRelayedStart(id, node, socket, pane string) {
	if id == "" || node == "" {
		return
	}
	d.mu.Lock()
	if d.startedRelays == nil {
		d.startedRelays = make(map[string]string)
	}
	d.startedRelays[id] = node
	if d.startedRelaySockets == nil {
		d.startedRelaySockets = make(map[string]string)
	}
	d.startedRelaySockets[id] = socket
	if d.startedRelayPanes == nil {
		d.startedRelayPanes = make(map[string]string)
	}
	d.startedRelayPanes[id] = pane
	d.mu.Unlock()
}

func (d *Daemon) sessionResume(ctx context.Context, p protocol.SessionResumeRequest) (protocol.StartedSession, error) {
	if p.Yolo != nil && ctoActor(ctx) == "" {
		return protocol.StartedSession{}, errors.New("yolo is only set by the CTO's session_change")
	}
	a, err := d.agentView(ctx, p.SessionID)
	if err != nil {
		return protocol.StartedSession{}, err
	}
	if p.MoveToBackground {
		if a.NodeID != d.cfg.NodeID {
			return protocol.StartedSession{}, errors.New("a session on another machine moves to the background from agent-net on that machine")
		}
		return d.moveToBackground(ctx, a, p.HerdrSocket, p.HerdrPaneID)
	}
	if a.NodeID != d.cfg.NodeID {
		return d.relaySessionResume(ctx, a, p.SessionID, p.HerdrSocket, p.HerdrPaneID, p.TrustFolder, p.Yolo, p.Model)
	}
	return d.resumeAgentWithModel(ctx, a, p.HerdrSocket, p.HerdrPaneID, p.TrustFolder, p.Yolo, p.Model)
}

// sessionResumeLocal resumes an offline session that must be on this machine.
// It is the gateway's path, so it never bounces the request again. trust is
// the owner's yes to the folder of an agy session, yolo the optional
// permission-skip choice, and model an optional explicit model override
// (see resumeAgentWithModel).
func (d *Daemon) sessionResumeLocal(ctx context.Context, sessionID string, trust bool, yolo *bool, wasOffline bool, model string) (protocol.StartedSession, error) {
	a, err := d.agentView(ctx, sessionID)
	if err != nil {
		return protocol.StartedSession{}, err
	}
	if a.NodeID != d.cfg.NodeID {
		return protocol.StartedSession{}, errors.New("session is not on this machine")
	}
	if wasOffline && a.Online && a.Harness == "codex" && a.Type != "cto" {
		if adapter, ok := d.adapters["codex"].(*codexAdapter); ok && adapter.isThread(a.NativeID) {
			a.Online = false
		}
	}
	return d.resumeAgentWithModel(ctx, a, "", "", trust, yolo, model)
}

// resumeAgent resumes a conversation in the background or in a pane. trust is
// the owner's yes to the folder for an agy conversation: it is passed to agy
// for this run and kept for later resumes. An agy resume is also trusted when
// its start was (agyTrusted). Other harnesses ignore trust. yolo sets the
// session's permission-skip record when it is not nil (see applyYolo); the
// harness launcher then passes the skip, so an automatic resume with no CTO
// call (nil) keeps it.
func (d *Daemon) resumeAgent(ctx context.Context, a protocol.AgentView, socket, pane string, trust bool, yolo *bool) (protocol.StartedSession, error) {
	return d.resumeAgentWithModel(ctx, a, socket, pane, trust, yolo, "")
}

// resumeAgentWithModel is resumeAgent with an optional explicit model override.
// When model is empty, the session keeps its durable model (requested_model,
// or else the last model reported by the harness).
func (d *Daemon) resumeAgentWithModel(ctx context.Context, a protocol.AgentView, socket, pane string, trust bool, yolo *bool, model string) (protocol.StartedSession, error) {
	if a.SessionID != "" && a.SessionID == d.ctoSessionID() {
		if err := refuseCTOSelfControl(ctx); err != nil {
			return protocol.StartedSession{}, err
		}
		return d.resumeCTOSession(ctx, a)
	}
	h := d.sessionHarness(a.Harness)
	if a.NativeID == "" || h == nil {
		return protocol.StartedSession{}, errors.New("Cannot resume this conversation here. Open it in the harness directly.")
	}
	// The gateway records a session whose harness reports status exited as
	// offline: a Claude background session keeps its process and session file
	// after /exit, but nothing can be attached to or delivered to it. Resume is
	// the only way back, and a live session stays refused so its conversation
	// never starts twice.
	if a.Online {
		return protocol.StartedSession{}, errors.New("session is already online")
	}
	if err := resumeModelRefusal(a.Harness, model); err != nil {
		return protocol.StartedSession{}, err
	}
	if attacher, ok := h.(sessionLiveAttacher); ok {
		if res, done, err := attacher.attachIfLive(ctx, d, a); done {
			return res, err
		}
	}
	info, err := os.Stat(a.Cwd)
	if err != nil || !info.IsDir() {
		return protocol.StartedSession{}, fmt.Errorf("session folder is gone: %s", a.Cwd)
	}
	d.applyYolo(a.Harness, a.NativeID, yolo)
	r := d.resumeRecord(a)
	if model != "" {
		r.Model = model
	}
	return h.resume(ctx, d, sessionResumeInput{a: a, r: r, socket: socket, pane: pane, trust: trust})
}

// resumeModelRefusal refuses a model on the resume of a harness that cannot
// take one there: the OpenCode service keeps the model of a session.
func resumeModelRefusal(harness, model string) error {
	if model != "" && harness == "opencode" {
		return errors.New("OpenCode keeps the model of a session, so a resume cannot change it: open the session and pick the model there")
	}
	return nil
}

// resumedModel returns the model a resume or wake should use: an explicit
// override when given, else the durable model stored on the gateway session
// record (requested_model, or else last reported model).
func resumedModel(a protocol.AgentView, explicit string) string {
	return firstNonEmpty(explicit, a.RequestedModel, a.Model)
}

func (d *Daemon) resumeRecord(a protocol.AgentView) protocol.StartedSession {
	return protocol.StartedSession{Resumes: a.SessionID, ID: protocol.NewID("start"), Status: "starting", NodeID: d.cfg.NodeID, Hostname: d.hostName(), Harness: a.Harness, Project: firstNonEmpty(a.Profile.Name, a.Title, a.NativeID), Path: a.Cwd, NativeID: a.NativeID, Model: resumedModel(a, ""), StartedAt: time.Now().Unix()}
}

// resumedRole is the role a woken or resumed session keeps. Only a merger has
// one, recorded on the session.
func resumedRole(a protocol.AgentView) string {
	if a.Type == "merger" {
		return "merger"
	}
	return ""
}

func (d *Daemon) relaySessionResume(ctx context.Context, a protocol.AgentView, sessionID, socket, pane string, trust bool, yolo *bool, model string) (protocol.StartedSession, error) {
	owner := d.ownerSessionID()
	if owner == "" {
		return protocol.StartedSession{}, errors.New("the owner session is not registered yet (is the gateway reachable?)")
	}
	frame := protocol.SessionRelay{Owner: owner, NodeID: a.NodeID, SessionID: sessionID, TrustFolder: trust, Yolo: yolo, Model: model, Requester: startRequester(ctx), ResumeOffline: !a.Online}
	res, err := decodeReply[protocol.StartedSession](d.call(ctx, protocol.FrameSessionResume, frame))
	if err != nil {
		return protocol.StartedSession{}, err
	}
	d.rememberRelayedStart(res.ID, firstNonEmpty(res.NodeID, a.NodeID), socket, pane)
	return d.remoteStartResult(ctx, res, socket, pane), nil
}

// startView says where the start may show the new session. It is only
// the optional view step after the start: the start itself works without a
// herdr pane or a TUI. relayed says the owner approved the start
// from another machine. That machine has no herdr location for the owner's
// TUI, so this one must return the attach plan for the owner's machine to wrap
// and open. background says nobody views the start now (a CTO proposal).
type startView struct {
	socket, pane        string
	relayed, background bool
}

// showStart is the optional view step of a start that worked: the plan goes
// to the owner's machine, or Enter opens it later.
func (d *Daemon) showStart(r *protocol.StartedSession, plan protocol.EnterPlan, view startView) {
	if view.background {
		r.EnterNote = "Enter opens it."
		return
	}
	opened := d.viewPlan(r.SessionID, r.Project, false, plan)
	if len(opened.Argv) == 0 || view.relayed {
		r.EnterPlan = &opened
		return
	}
	r.EnterNote = "Enter opens it."
	if d.herdrBinary("") == "" {
		r.EnterNote += " " + herdrInstallNote
	}
}

// noteRequestedModel records on a registered session the model its start or
// resume asked for, and reports it at once, so a later resume and the session
// list know what the session should run.
func (d *Daemon) noteRequestedModel(harness, nativeID, model string) {
	if model == "" {
		return
	}
	d.mu.Lock()
	ls := d.sessions[key(harness, nativeID)]
	if ls != nil {
		ls.requestedModel = model
	}
	d.mu.Unlock()
	if ls != nil {
		d.goBackground(func() { d.pushSession(ls) })
	}
}

// reservePendingStartAgent holds the chosen Agent for a start that has no
// conversation yet.
func (d *Daemon) reservePendingStartAgent(ctx context.Context, r protocol.StartedSession) error {
	if r.AgentID == "" {
		return nil
	}
	return d.reserveStartAgent(ctx, r.Harness, "", r.AgentID, r.ID, r.Path, r.Project)
}

// recordStartedSession keeps the state of a start for those who ask for it.
func (d *Daemon) recordStartedSession(r protocol.StartedSession) {
	d.rememberSessionProcess(r)

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.startedSessions == nil {
		d.startedSessions = make(map[string]protocol.StartedSession)
	}
	d.startedSessions[r.ID] = r
}

// The launch marker exists before the gateway assigns a session ID. Keep the
// link on disk so losing a process's parent chain does not lose its owner.
func (d *Daemon) rememberSessionProcess(r protocol.StartedSession) {
	if d.st != nil && r.SessionID != "" && r.ID != "" {
		marker := r.ID
		if r.Harness == "opencode" {
			marker = "opencode:" + r.NativeID
		}
		if _, err := d.st.db.Exec(`INSERT INTO cleanup_sessions(marker,session_id,ended_at) VALUES(?,?,0) ON CONFLICT(marker) DO UPDATE SET session_id=excluded.session_id,ended_at=CASE WHEN cleanup_sessions.session_id=excluded.session_id THEN cleanup_sessions.ended_at ELSE 0 END`, marker, r.SessionID); err != nil {
			d.Logf("process.session_record error=%q", err)
		}
		if r.Resumes != "" && d.sessionMarkerLive(r.SessionID) {
			if _, err := d.st.db.Exec(`UPDATE cleanup_sessions SET session_id=?,ended_at=0 WHERE session_id=?`, r.SessionID, r.Resumes); err != nil {
				d.Logf("process.session_record error=%q", err)
			}
		}
	}
}

// awaitSessionID waits until discovery has registered the conversation and
// returns its gateway session ID.
func (d *Daemon) awaitSessionID(ctx context.Context, harness, native string) (string, error) {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if id := d.SessionID(harness, native); id != "" {
			return id, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
		}
	}
}

// finishStartedSession records how a background start ended and tells of it. A
// failure is reported before the failed state is visible, so a poller that sees
// "failed" also finds the log line and the gateway event.
func (d *Daemon) finishStartedSession(r protocol.StartedSession, notify bool) {
	if r.Status == "failed" {
		d.releaseRepoStart(r)
		d.failStartAgent(r)
		d.startFailed(r, notify)
	}
	d.recordStartedSession(r)
	if r.Status == "started" && notify {
		d.notifySessionStart(r)
	}
}

// sessionStartGet answers for a local start or asks the machine that holds a
// relayed one.
func (d *Daemon) sessionStartGet(ctx context.Context, id string) (protocol.StartedSession, error) {
	d.mu.Lock()
	r, ok := d.startedSessions[id]
	node := d.startedRelays[id]
	socket := d.startedRelaySockets[id]
	pane := d.startedRelayPanes[id]
	d.mu.Unlock()
	if ok {
		return r, nil
	}
	if node == "" {
		return r, errors.New("unknown session start")
	}
	remote, err := d.relayedStartGet(ctx, id, node)
	if err != nil {
		return r, err
	}
	return d.remoteStartResult(ctx, remote, socket, pane), nil
}

// relayedStartGet asks the machine that runs a relayed start for its state.
func (d *Daemon) relayedStartGet(ctx context.Context, id, node string) (protocol.StartedSession, error) {
	owner := d.ownerSessionID()
	if owner == "" {
		return protocol.StartedSession{}, errors.New("the owner session is not registered yet (is the gateway reachable?)")
	}
	remote, err := decodeReply[protocol.StartedSession](d.call(ctx, protocol.FrameSessionGet, protocol.SessionRelay{Owner: owner, NodeID: node, StartID: id}))
	if err != nil {
		return protocol.StartedSession{}, err
	}
	if remote.NodeID == "" {
		remote.NodeID = node
	}
	return remote, nil
}

// sessionStartGetLocal answers the gateway for a start on this machine.
func (d *Daemon) sessionStartGetLocal(id string) (protocol.StartedSession, error) {
	d.mu.Lock()
	r, ok := d.startedSessions[id]
	d.mu.Unlock()
	if r.AgentID != "" || !ok {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		status, err := d.startAgentStatus(ctx, id)
		if err == nil && status.Status == "failed" {
			r.ID, r.Status, r.Error, r.AgentID = id, "failed", status.Error, ""
			if ok {
				d.mu.Lock()
				d.startedSessions[id] = r
				d.mu.Unlock()
			}
			return r, nil
		}
	}
	if !ok {
		return r, errors.New("unknown session start")
	}
	return r, nil
}

// reserveStartAgent is reachable from owner starts and approved CTO proposals.
// Old gateways must refuse explicit selection instead of silently using a default.
func (d *Daemon) reserveStartAgent(ctx context.Context, harness, native, agent string, launch ...string) error {
	p := protocol.SessionAgentReservation{Owner: d.ownerSessionID(), Harness: harness, NativeID: native, AgentID: agent}
	if len(launch) >= 2 {
		p.Ref, p.Cwd = launch[0], launch[1]
		if len(launch) > 2 {
			p.Project = launch[2]
		}
	}
	_, err := d.call(ctx, "session.agent.reserve", p)
	return err
}

func (d *Daemon) startAgentStatus(ctx context.Context, ref string) (protocol.StartedSession, error) {
	return decodeReply[protocol.StartedSession](d.call(ctx, "session.agent.status", protocol.SessionAgentReservation{Owner: d.ownerSessionID(), Ref: ref}))
}

// applyStartName gives a registered new session the name the start asked for.
// It is the same call as session_rename, so the name is fixed as an owner name
// (decision 0033). The session is already running when this happens, so a
// refused name, for example one another live session has, is reported in
// NameError and never fails the start or moves the session off its Agent.
func (d *Daemon) applyStartName(ctx context.Context, r *protocol.StartedSession) {
	if r.StartName == "" || r.SessionID == "" {
		return
	}
	if _, err := d.renameSession(ctx, protocol.SessionRenameRequest{SessionID: r.SessionID, Name: r.StartName}); err != nil {
		r.NameError = err.Error()
		d.Logf("session start %s: name %q refused: %v", r.ID, r.StartName, err)
	}
}

// startRegistered is the step every harness takes once the daemon has
// registered the session of a start.
func (d *Daemon) startRegistered(ctx context.Context, r *protocol.StartedSession) error {
	d.rememberSessionProcess(*r)
	d.applyStartName(ctx, r)
	if err := d.checkStartAgent(ctx, *r); err != nil || r.Type != "merger" {
		return err
	}
	old, err := d.setMerger(ctx, r.Project, d.cfg.NodeID, r.SessionID, r.Actor)
	if old != "" && err != nil {
		// The new merger holds the role, so the start stands.
		d.Logf("merger.start: %v", err)
		return nil
	}
	return err
}

func (d *Daemon) checkStartAgent(ctx context.Context, r protocol.StartedSession) error {
	if r.AgentID == "" {
		return nil
	}
	status, err := d.startAgentStatus(ctx, r.ID)
	if err != nil {
		return err
	}
	if status.Status == "failed" {
		return errors.New(status.Error)
	}
	return nil
}

func (d *Daemon) failStartAgent(r protocol.StartedSession) {
	if r.AgentID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := d.call(ctx, "session.agent.reserve", protocol.SessionAgentReservation{Owner: d.ownerSessionID(), AgentID: r.AgentID, Harness: r.Harness, Ref: r.ID, Cwd: r.Path, Project: r.Project, NativeID: r.NativeID, Failed: true})
	if err != nil {
		d.Logf("Agent choice failure report for %s: %v", r.ID, err)
	}
}

// startFailed reports a start that was answered as starting and then failed in
// the background. It writes one daemon log line, tells the gateway, and, for a
// start the owner asked for (notify), shows the error in the owner's TUI, as a
// successful start is shown. Call it before r is stored as failed, so that a
// poller who sees "failed" also finds the log line and the gateway event.
func (d *Daemon) startFailed(r protocol.StartedSession, notify bool) {
	d.Logf("event=session.start_failed start=%s project=%s harness=%s error=%q", r.ID, r.Project, r.Harness, r.Error)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := d.call(ctx, "session.start.failed", protocol.SessionStartFailure{Owner: d.ownerSessionID(), StartID: r.ID,
		Project: r.Project, Harness: r.Harness, Error: r.Error, Requester: r.Requester, ErrorCode: r.ErrorCode, Hostname: r.Hostname})
	if err != nil {
		d.Logf("session start %s: the gateway did not record the failure: %v", r.ID, err)
	}
	if notify {
		d.notifySessionStartFailed(r)
	}
}

// startRequesterKey carries the session that asked for a start (the CTO) to
// the place where the start fails, which can be long after the call returned.
type startRequesterKey struct{}

func startRequester(ctx context.Context) string {
	s, _ := ctx.Value(startRequesterKey{}).(string)
	return s
}

// repoStartReservation returns a structured refusal so the caller can offer a
// settings change without parsing an error string.
func (d *Daemon) repoStartReservation(ctx context.Context, p protocol.RepoStartReservation) (protocol.RepoStartResult, error) {
	return decodeReply[protocol.RepoStartResult](d.call(ctx, "session.repo.reserve", p))
}

func (d *Daemon) bindRepoStart(ctx context.Context, r protocol.StartedSession) error {
	if !r.LimitReserved {
		return nil
	}
	_, err := d.repoStartReservation(ctx, protocol.RepoStartReservation{Owner: d.ownerSessionID(), Ref: r.ID, Project: r.Project, Harness: r.Harness, NativeID: r.NativeID})
	return err
}
func (d *Daemon) releaseRepoStart(r protocol.StartedSession) {
	if !r.LimitReserved {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := d.repoStartReservation(ctx, protocol.RepoStartReservation{Owner: d.ownerSessionID(), Ref: r.ID, Release: true})
	if err != nil {
		d.Logf("release Repo start reservation %s: %v", r.ID, err)
	}
}

// notifyRequesterStartFailed asks the gateway to send its own failure notice.
// The machine that ran a remote start already recorded the failure event.
func (d *Daemon) notifyRequesterStartFailed(requester string, r protocol.StartedSession) {
	if requester == "" || requester == d.ownerSessionID() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := d.call(ctx, "session.start.failed", protocol.SessionStartFailure{Owner: d.ownerSessionID(), StartID: r.ID, Project: r.Project, Harness: r.Harness, Error: r.Error, ErrorCode: r.ErrorCode, Hostname: r.Hostname, Requester: requester, NoticeOnly: true})
	if err != nil {
		d.Logf("session start %s: requester was not told of failure: %v", r.ID, err)
	}
}

func (d *Daemon) recordSessionEnd(id string) {
	if d.st == nil || id == "" {
		return
	}
	if _, err := d.st.db.Exec(`UPDATE cleanup_sessions SET ended_at=? WHERE session_id=? AND ended_at=0`, time.Now().UnixNano(), id); err != nil {
		d.Logf("process.session_record error=%q", err)
	}
}
