package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/claudetrust"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

type claudeSessionHarness struct{}

func (claudeSessionHarness) prepareStart(ctx context.Context, d *Daemon, in sessionStartPrepInput) (sessionStartPrepResult, error) {
	p, sessionPath, branch, created := in.p, in.sessionPath, in.branch, in.created
	// Claude Code refuses an untrusted folder in `claude --bg`, so the answer is
	// asked here for a project name and a typed path alike.
	// A merger's own folder holds the project's code, so the owner's trust
	// is asked for the project folder, as when the merger ran there.
	trustPath := sessionPath
	if p.Merger {
		trustPath = in.project.Path
	}
	needTrust, err := ownerClaudeTrust(trustPath, created, p.Folder == protocol.FolderWorktree, p.TrustClaude)
	if err != nil {
		return sessionStartPrepResult{}, err
	}
	// The owner's yes to the folder is also the yes to the servers the
	// folder's own .mcp.json declares, so one approval starts the session.
	// An explicit mcp_servers choice still wins over it.
	trustMCP := p.TrustClaude && !created && p.MCPServers == ""
	if needTrust {
		trustServers := mcpServerNames(claudeMCPServersIn(trustPath))
		// The gateway raises the owner's one-click trust ask, even when the
		// start runs on this machine and never crosses the gateway relay.
		go d.reportTrustNeed(context.Background(), trustPath, in.project.Name, d.ownerSessionID(), trustServers)
		return sessionStartPrepResult{early: &protocol.StartedSession{ID: protocol.NewID("start"), Status: "needs_trust",
			NodeID: d.cfg.NodeID, Hostname: d.hostName(), Harness: p.Harness,
			Project: in.project.Name, Path: trustPath, Branch: branch, Model: p.Model,
			TrustMCPServers: trustServers, StartedAt: time.Now().Unix()}}, nil
	}
	if p.Merger {
		if err := claudetrust.Set(sessionPath); err != nil {
			return sessionStartPrepResult{}, fmt.Errorf("cannot trust %s for Claude Code: %w", sessionPath, err)
		}
	}
	// The choice for the .mcp.json servers is stored in the launch folder before
	// Claude Code starts, so its first run does not stop on the approval prompt.
	// A new worktree is a new folder for Claude Code: copy the answers the
	// owner gave for the project's main checkout, then apply the choice.
	main := in.project.Path
	if sessionPath == in.project.Path {
		main = ""
	}
	mcpChoice, err := d.prepareClaudeMCP(main, sessionPath, p.MCPServers)
	if err != nil {
		return sessionStartPrepResult{}, err
	}
	if trustMCP {
		own, err := claudeMCPApproveOwn(sessionPath, nil)
		if err != nil {
			return sessionStartPrepResult{}, fmt.Errorf("cannot approve the folder's MCP servers: %w", err)
		}
		if len(own.Added) > 0 || len(own.Restored) > 0 {
			mcpChoice = &own
		}
	}
	return sessionStartPrepResult{mcpChoice: mcpChoice, background: p.CTOProposal}, nil
}

func (claudeSessionHarness) start(ctx context.Context, d *Daemon, in sessionStartInput) (protocol.StartedSession, error) {
	p, r, first := in.p, in.r, in.first
	if err := d.reservePendingStartAgent(ctx, r); err != nil {
		return protocol.StartedSession{}, err
	}
	name := r.Project
	if p.Merger {
		name += " merger"
	}
	// The MCP choice for the .mcp.json servers of this folder goes in the
	// launch settings too, so the start does not depend on the settings file.
	// Mouse tracking comes from the user's Claude settings, which the daemon
	// owns (decision 0128); a launch carries no copy of it.
	launch := claudeStartInput{
		Name:          name,
		Settings:      claudeSettingsWithMCPAnswers("", r.Path),
		Model:         p.Model,
		MCPProfile:    toolcatalog.Role(r.MCPProfile),
		AutoMemoryOff: r.AutoMemoryOff,
		FullPower:     r.FullPower,
		InitialPrompt: r.InitialPrompt,
		RoleSkills:    r.RoleSkills,
		Yolo:          r.Yolo,
	}
	if p.AgentID == "" {
		// Claude Code records a command-line prompt as typed by a human. Only
		// a message the owner wrote may count as the owner's words there.
		launch.FirstMessage, first = p.FirstMessage, startFirstMessage{}
		launch.NonOwnerFirstMessage = !p.FirstMessageByOwner
	}
	spec := d.claudeStartSpec(launch)
	view := startView{socket: p.HerdrSocket, pane: p.HerdrPaneID, relayed: in.relayed, background: p.CTOProposal}
	return d.launchOwnerClaude(r, in.bin, spec, view, in.notify, first), nil
}

func (claudeSessionHarness) resume(ctx context.Context, d *Daemon, in sessionResumeInput) (protocol.StartedSession, error) {
	bin, err := d.harnessBinary("claude")
	if err != nil {
		return protocol.StartedSession{}, err
	}
	r := in.r
	a := in.a
	if r.Model != "" {
		a.RequestedModel = r.Model
	}
	spec, model := d.claudeResumeSpec(a)
	r.Model = model
	r.Requester = startRequester(ctx)
	return d.launchOwnerClaude(r, bin, spec, startView{socket: in.socket, pane: in.pane}, false, startFirstMessage{}), nil
}

func (claudeSessionHarness) wake(ctx context.Context, d *Daemon, a protocol.AgentView, token string, autonomy bool) error {
	return d.wakeClaude(ctx, a.SessionID, token, autonomy)
}

// moveToBackground ends the terminal client of a Claude session the owner
// started by hand and resumes it as a background job. The agent-net session
// ID stays (launchOwnerClaude rebinds it, as for any resume), so its workers,
// changes and messages stay with it. The owner confirmed this in the front
// end; it is never done on its own.
func (d *Daemon) moveToBackground(ctx context.Context, a protocol.AgentView, socket, pane string) (protocol.StartedSession, error) {
	ls := d.sessionByID(a.SessionID)
	if ls == nil {
		return protocol.StartedSession{}, errors.New("session is not known on this machine")
	}
	info := d.infoOf(ls)
	kind := ""
	if p, ok := d.adapters["claude"].(EnterRefProvider); ok {
		kind, _ = p.EnterRef(info.NativeID)
	}
	if info.Harness != "claude" || info.Worker != nil || kind == "bg" || info.Mode == protocol.ModeBackground || info.NativeID == "" {
		return protocol.StartedSession{}, errors.New("only a Claude session started in a terminal can be moved to the background")
	}
	if st, err := os.Stat(a.Cwd); err != nil || !st.IsDir() {
		return protocol.StartedSession{}, fmt.Errorf("session folder is gone: %s", a.Cwd)
	}
	bin, err := d.harnessBinary("claude")
	if err != nil {
		return protocol.StartedSession{}, err
	}
	pid, err := d.stopTerminalSession(ctx, ls, info)
	if err != nil {
		return protocol.StartedSession{}, err
	}
	// Claude refuses to resume a conversation while its first client lives.
	for {
		if _, live := procToken(pid); !live {
			break
		}
		select {
		case <-ctx.Done():
			return protocol.StartedSession{}, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	spec, model := d.claudeResumeSpec(a)
	r := d.resumeRecord(a)
	r.Model = model
	return d.launchOwnerClaude(r, bin, spec, startView{socket: socket, pane: pane}, false, startFirstMessage{}), nil
}

// claudeResumeSpec is the owner resume. The wake fallback uses the same spec,
// so a wake and session_change resume open the same way. model is the model
// the spec names, empty when Claude keeps its own choice.
// claudeResumeTarget returns nativeID when its transcript exists, or else the
// source native ID last resumed for key if that transcript exists.
func (d *Daemon) claudeResumeTarget(key, nativeID, cwd string) string {
	if nativeID == "" || claudeTranscriptExists(d.claudeProjectsDir(), nativeID, cwd) {
		return nativeID
	}
	if src := d.st.claudeResumeSource(key); src != "" && claudeTranscriptExists(d.claudeProjectsDir(), src, cwd) {
		return src
	}
	return nativeID
}

// noteClaudeResumeResult remembers resume as the fallback source for key when
// Claude assigned a new session ID whose transcript does not exist on disk yet.
func (d *Daemon) noteClaudeResumeResult(key, resume, live, cwd string) {
	if key == "" || resume == "" {
		return
	}
	if live == "" || live == resume || claudeTranscriptExists(d.claudeProjectsDir(), live, cwd) {
		d.st.forgetClaudeResumeSource(key)
		return
	}
	d.st.rememberClaudeResumeSource(key, resume)
}

func (d *Daemon) claudeResumeSpec(a protocol.AgentView) (spec claudeBackground, model string) {
	// Claude Code resumes a conversation on its own default model unless told
	// otherwise. Resume goes back to the model the session was asked to run,
	// or else the one it runs, and uses Claude's default only when the session
	// never had one.
	model = resumedModel(a, "")
	resume := d.claudeResumeTarget(a.SessionID, a.NativeID, a.Cwd)
	yolo := d.yoloOn("claude", resume) || d.yoloOn("claude", a.NativeID)
	spec = d.claudeStartSpec(claudeStartInput{Resume: resume, Model: model, Settings: claudeSettingsWithMCPAnswers("", a.Cwd), Yolo: yolo})
	return spec, model
}

// claudeClaimOutcome is the result of handling a Claude MCP hello or hook
// against d.claudeStarts.
type claudeClaimOutcome int

const (
	claudeClaimSkipped claudeClaimOutcome = iota
	claudeClaimAlreadyClosed
	claudeClaimClaimed
)

// claudeStartWait is a Claude start or resume waiting for its session to
// announce itself through agent-net mcp, cto-mcp, or a hook.
type claudeStartWait struct {
	path    string
	jobID   string
	resume  bool
	preset  string // previous native ID when resume is true
	cto     bool
	native  string // claimed session ID
	pid     int    // best-effort session process PID hint
	mcpSeen bool
	claimed chan struct{}
	closed  bool
}

func (d *Daemon) registerClaudeStart(ref, path, resume string, cto bool) {
	if ref == "" {
		return
	}
	d.mu.Lock()
	if d.claudeStarts == nil {
		d.claudeStarts = map[string]*claudeStartWait{}
	}
	d.claudeStarts[ref] = &claudeStartWait{
		path:    path,
		resume:  resume != "",
		preset:  resume,
		cto:     cto,
		claimed: make(chan struct{}),
	}
	d.mu.Unlock()
}

func (d *Daemon) setClaudeStartJob(ref, jobID string) {
	if ref == "" || jobID == "" {
		return
	}
	d.mu.Lock()
	if s := d.claudeStarts[ref]; s != nil {
		s.jobID = jobID
	}
	d.mu.Unlock()
}

func (d *Daemon) claudeStartClaimed(ref string) <-chan struct{} {
	if ref == "" {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if s := d.claudeStarts[ref]; s != nil {
		return s.claimed
	}
	return nil
}

func (d *Daemon) claudeStartResult(ref string) (native string, pid int, ok bool) {
	if ref == "" {
		return "", 0, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if s := d.claudeStarts[ref]; s != nil && s.closed && s.native != "" {
		return s.native, s.pid, true
	}
	return "", 0, false
}

func (d *Daemon) claudeStartMCPSeen(ref string) bool {
	if ref == "" {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if s := d.claudeStarts[ref]; s != nil {
		return s.mcpSeen
	}
	return false
}

func (d *Daemon) forgetClaudeStart(ref string) {
	if ref == "" {
		return
	}
	d.mu.Lock()
	delete(d.claudeStarts, ref)
	d.mu.Unlock()
}

// claudePeerParentHint returns the parent PID as a best-effort process hint
// for a Claude MCP or hook peer. Identity is anchored on start_ref, never on
// ancestry.
func claudePeerParentHint(peerPID int) int {
	if peerPID <= 1 {
		return 0
	}
	if ppid, err := parentPID(peerPID); err == nil && ppid > 1 {
		return ppid
	}
	return 0
}

func (d *Daemon) claimClaudeStart(ref, native, cwd string, peerPID int, fromMCP, cto bool) (claudeClaimOutcome, string) {
	if ref == "" {
		return claudeClaimSkipped, "missing_start_ref"
	}
	hintPID := claudePeerParentHint(peerPID)
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.claudeStarts[ref]
	if s == nil {
		return claudeClaimSkipped, "unknown_start"
	}
	if fromMCP {
		s.mcpSeen = true
	}
	if s.closed {
		return claudeClaimAlreadyClosed, "already_closed"
	}
	if fromMCP && s.cto != cto {
		return claudeClaimSkipped, "wrong_client"
	}
	if !fromMCP && s.cto {
		return claudeClaimSkipped, "wrong_client"
	}
	if native == "" {
		return claudeClaimSkipped, "missing_session_id"
	}
	if s.path != "" && cwd != "" && !sameDir(cwd, s.path) {
		return claudeClaimSkipped, "wrong_folder"
	}
	s.native = native
	if hintPID > 1 {
		s.pid = hintPID
	}
	s.closed = true
	close(s.claimed)
	return claudeClaimClaimed, "start_ref"
}

// noteClaudeMCPStart handles start_ref sent by `agent-net mcp` or `cto-mcp`
// in hello, and logs one line with start_ref, session, and outcome/reason.
func (d *Daemon) noteClaudeMCPStart(ref, native, cwd string, peerPID int, cto bool) (claudeClaimOutcome, string) {
	outcome, reason := d.claimClaudeStart(ref, native, cwd, peerPID, true, cto)
	status := "skipped"
	if outcome == claudeClaimClaimed {
		status = "claimed"
	}
	client := "mcp"
	if cto {
		client = "cto-mcp"
	}
	d.Logf("claude mcp hello: client=%s start_ref=%s session=%s cwd=%q pid=%d outcome=%s reason=%s",
		client, ref, native, cwd, peerPID, status, reason)
	return outcome, reason
}

func (d *Daemon) hasOpenClaudeStart(ref string) bool {
	if ref == "" {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.claudeStarts[ref]
	return s != nil && !s.closed
}

// claimClaudeHookStart handles start_ref reported by a Claude Code hook. It
// returns without logging when ref does not match an open start, because every
// hook from a running session carries its session ID as start_ref.
func (d *Daemon) claimClaudeHookStart(event, ref, native, cwd string, peerPID int) {
	if !d.hasOpenClaudeStart(ref) {
		return
	}
	outcome, reason := d.claimClaudeStart(ref, native, cwd, peerPID, false, false)
	if reason == "unknown_start" || reason == "missing_start_ref" || reason == "already_closed" {
		return
	}
	status := "skipped"
	if outcome == claudeClaimClaimed {
		status = "claimed"
	}
	d.Logf("claude hook: event=%s start_ref=%s session=%s cwd=%q pid=%d outcome=%s reason=%s",
		event, ref, native, cwd, peerPID, status, reason)
}

// launchOwnerClaude starts an owner Claude session through startBackground and
// tracks it until the daemon has registered it. first is sent to the session
// once it is registered; it is empty when the launch carried it as its prompt.
func (d *Daemon) launchOwnerClaude(r protocol.StartedSession, bin string, spec claudeBackground, view startView, notify bool, first startFirstMessage) protocol.StartedSession {
	path := d.sessionSearchPATH()
	spec.Settings = claudeSessionPATH(spec.Settings, path)
	spec.Settings = claudeSessionEnv(spec.Settings, "AGENT_NET_SESSION", r.ID)
	spec.StartRef = r.ID
	resume := spec.Resume
	r.LaunchedAt = time.Now()
	d.recordStartedSession(r)
	// The launch belongs to the daemon, not the requesting socket. Cancelling a
	// request or closing the TUI must not stop an owner's background session.
	d.wg.Add(1)
	go func(r protocol.StartedSession) {
		defer d.wg.Done()
		cctx, cancel := context.WithTimeout(d.ctoCtx, d.workerSettings("").StartTimeout)
		defer cancel()
		d.claudeStartMu.Lock()
		sf, err := d.startBackground(cctx, bin, r.Path, spec, "", nil, nil)
		if err == nil && r.Resumes != "" && sf.SessionID != "" {
			d.noteClaudeResumeResult(r.Resumes, resume, sf.SessionID, r.Path)
			// The skip belongs to the conversation, also when Claude gives
			// the resumed one a new native ID.
			d.moveYolo("claude", r.NativeID, sf.SessionID)
			d.moveYolo("claude", resume, sf.SessionID)
		}
		if err == nil && r.Resumes == "" && r.Yolo && sf.SessionID != "" {
			d.rememberYolo("claude", sf.SessionID)
		}
		if err == nil && r.Resumes != "" && sf.SessionID != "" && sf.SessionID != r.NativeID {
			// Claude gives a resumed background conversation a new native ID.
			// Keep the gateway record, and with it every worker, change and
			// message that belongs to the session. Discovery takes this lock,
			// so it cannot register the copy first.
			if rerr := d.rebindResumedSession(cctx, r.Resumes, sf.SessionID); rerr != nil {
				d.Logf("session resume: could not keep the session ID of %s: %v", r.Resumes, rerr)
			}
		}
		d.claudeStartMu.Unlock()
		if err == nil {
			r.NativeID, r.JobID = sf.SessionID, sf.JobID
			err = d.bindRepoStart(cctx, r)
			if err == nil && r.AgentID != "" {
				err = d.reserveStartAgent(cctx, "claude", sf.SessionID, r.AgentID, r.ID, r.Path, r.Project)
			}
		}
		if err == nil {
			d.recordStartedSession(r)
			if r.SessionID, err = d.awaitSessionID(cctx, "claude", sf.SessionID); err != nil {
				err = fmt.Errorf("the daemon did not register the Claude session: %w", err)
			}
		}
		if err == nil {
			// A new conversation that could not keep the old ID hands its work
			// over to the record it registered.
			d.adoptResumedSession(cctx, r.Resumes, r.SessionID)
			d.noteRequestedModel("claude", sf.SessionID, r.Model)
			err = d.startRegistered(cctx, &r)
		}
		if err == nil {
			if err = d.sendFirstMessage(cctx, r.SessionID, first); err != nil {
				keepUnsentFirstMessage(&r, first)
			}
		}
		if err != nil {
			r.Status, r.Error = "failed", err.Error()
			if r.Resumes != "" {
				// Whoever asked for a resume waits for the launch and gets
				// this error as the answer.
				r.Requester = ""
			}
			var blocked *claudeMCPApprovalError
			if errors.As(err, &blocked) {
				r.ErrorCode, r.JobID, r.JobAlive, r.MCPServers = protocol.StartErrorMCPApprovalNeeded, blocked.JobID, blocked.Alive, blocked.Servers
			}
		} else if r.Type == "merger" {
			r.Status = "started"
		} else {
			job := r.JobID
			if job == "" && len(r.NativeID) >= 8 {
				job = r.NativeID[:8]
			}
			// Claude Code ignores the mouse variable on the attach client; the
			// user's Claude settings carry it (decision 0128).
			plan := claudePlanEnvAlways(protocol.EnterPlan{Argv: []string{bin, "attach", job}, Dir: r.Path, Host: r.Hostname,
				Note: "Press ctrl+] to come back here; the session keeps running."})
			if job == "" {
				plan.Argv = nil
				plan.Note = "The session started but has no Claude background ID to attach."
			}
			d.showStart(&r, plan, view)
			r.Status = "started"
		}
		d.finishStartedSession(r, notify)
	}(r)
	return r
}

// wakeRetiredClaude is the background wake for a queued message. A known local
// non-worker with an unambiguous retired record wakes from it. When the record
// is missing, ambiguous or not retired and no record shows a live process, the
// wake falls back to the owner resume path. The record, not gateway presence,
// is authoritative about a stop or removal by the owner.
func (d *Daemon) wakeRetiredClaude(ctx context.Context, id, token string) error {
	return d.wakeSession(ctx, id, token, false)
}

// claudeAgentRecord is one entry of `claude agents --json --all`.
type claudeAgentRecord struct {
	ID        string `json:"id"`
	SessionID string `json:"sessionId"`
	Kind      string `json:"kind"`
	PID       int    `json:"pid"`
	Cwd       string `json:"cwd"`
	State     string `json:"state"`
}

// interactiveRecordClear tells whether one record of the session lets an
// autonomy wake go ahead, whatever the session's mode. A live record, one that
// names another session, and a background record that did not finish or is in
// another folder all stop it. A record with no kind counts as background only
// for a session recorded as background, as the retired check reads it. A
// finished or stopped background run leaves its record behind, so a finished or
// stopped one in the session's folder (or a parent folder that contains it) does
// not: the session's owner resumes it the same way.
func interactiveRecordClear(record claudeAgentRecord, identity bool, mode, cwd string) bool {
	if !identity || record.PID != 0 {
		return false
	}
	kind := record.Kind
	if kind == "" && mode == protocol.ModeBackground {
		kind = "background"
	}
	switch kind {
	case "interactive":
		return true
	case "background", "bg":
		return (record.State == "done" || record.State == "stopped") && record.Cwd != "" && within(cwd, record.Cwd)
	}
	return false
}

// wakeClaude is the Claude wake. A background session is resumed from a
// retired record, or through the owner resume path when the record is missing,
// ambiguous or not retired and no record shows a live process. With autonomy
// wake the gateway also asks for an interactive session, which is resumed in
// the background the same way (never a view).
func (d *Daemon) wakeClaude(ctx context.Context, id, token string, autonomy bool) error {
	path := d.sessionSearchPATH()
	ctx, cancel := context.WithTimeout(ctx, 110*time.Second)
	defer cancel()
	for !d.claudeStartMu.TryLock() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	locked := true
	defer func() {
		if locked {
			d.claudeStartMu.Unlock()
		}
	}()
	a, err := d.agentView(ctx, id)
	if err != nil {
		return err
	}
	// The shared guard names the harness in lower case; this refusal keeps its words.
	if a.NodeID != d.cfg.NodeID || a.Harness != "claude" || a.Worker != nil || a.NativeID == "" || a.Online {
		return errors.New("not an offline local Claude owner session")
	}
	if err := d.wakeGuard(a); err != nil {
		return err
	}
	bin, err := d.harnessBinary("claude")
	if err != nil {
		return err
	}
	listCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(listCtx, bin, "agents", "--json", "--all").Output()
	if err != nil {
		return fmt.Errorf("cannot read Claude background records: %w", err)
	}
	var agents []claudeAgentRecord
	if err := json.Unmarshal(out, &agents); err != nil {
		return errors.New("cannot parse Claude background records")
	}
	matches := 0
	retired := false
	live := false
	launchDir := a.Cwd
	// An interactive session that is not running has no background record to
	// check, so its absence is normal. Anything live, or any record that does
	// not say plainly what it is, is not. With autonomy wake, every record of
	// the session must be clear, whatever the session's mode.
	interactive := autonomy
	for _, record := range agents {
		// Some Claude records carry the full session ID. When they do, it
		// must agree; otherwise use the short job ID only as a prefix.
		// Count every prefix collision, including in another folder.
		prefix := len(record.ID) >= 8 && strings.HasPrefix(a.NativeID, record.ID)
		full := record.SessionID != "" && record.SessionID == a.NativeID
		if !prefix && !full {
			continue
		}
		matches++
		identity := full || (prefix && record.SessionID == "")
		if identity && (record.PID != 0 || record.State == "working" || record.State == "running") {
			live = true
		}
		background := record.Kind == "background" || record.Kind == "bg" || (record.Kind == "" && a.Mode == protocol.ModeBackground)
		cwdOK := record.Cwd != "" && within(a.Cwd, record.Cwd)
		retired = identity && background && record.PID == 0 && (record.State == "done" || record.State == "stopped") && cwdOK
		if retired {
			launchDir = record.Cwd
		}
		if !interactiveRecordClear(record, identity, a.Mode, a.Cwd) {
			interactive = false
		}
	}
	if !(matches == 1 && retired) && !interactive {
		// A live record is not the offline session the gateway asked about. An
		// interactive session without autonomy is not eligible for a retired
		// wake, so the fallback must not make it one.
		if live || (!autonomy && a.Mode == protocol.ModeForeground) {
			return errors.New("Claude background record is missing, ambiguous, or not retired")
		}
		// The record guard is stricter than the owner's resume: a record can be
		// missing, ambiguous or unfinished while `claude --bg --resume` still
		// opens the conversation, which is what session_change resume runs.
		// Take that same path, then let discovery register the session so the
		// queued message is delivered.
		d.log.Printf("session wake: no retired Claude record for %s; resuming as owner resume does", id)
	}
	// This is the same background launcher as owner resume, without any view.
	// The MCP choice of the folder goes in the launch settings, as on resume.
	spec, model := d.claudeResumeSpec(a)
	spec.Settings = claudeSessionPATH(spec.Settings, path)
	spec.Settings = claudeSessionEnv(spec.Settings, "AGENT_NET_SESSION", id)
	spec.StartRef = id
	sf, err := d.startBackground(ctx, bin, launchDir, spec, "", nil, nil)
	if err != nil {
		return err
	}
	d.noteClaudeResumeResult(id, spec.Resume, sf.SessionID, launchDir)
	// A Claude copy gets a new native ID; its permission-skip record follows.
	d.moveYolo("claude", a.NativeID, sf.SessionID)
	d.moveYolo("claude", spec.Resume, sf.SessionID)
	if sf.SessionID != a.NativeID {
		if token == "" {
			return errors.New("resumed Claude copy has no wake token")
		}
		_, err = d.call(ctx, protocol.FrameSessionWakeRebind, map[string]string{"session_id": id, "token": token, "native_id": sf.SessionID})
		if err != nil {
			return fmt.Errorf("cannot register resumed Claude copy: %w", err)
		}
	}
	// Discovery takes the same lock. Release it as soon as the launched
	// session file is known, as the normal Claude resume path does.
	d.claudeStartMu.Unlock()
	locked = false
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if ls := d.sessionByID(id); ls != nil {
			d.noteRequestedModel("claude", sf.SessionID, model)
			d.rememberSessionProcess(protocol.StartedSession{ID: id, SessionID: id, Harness: "claude", NativeID: sf.SessionID})
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("resumed Claude session did not register: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func (claudeSessionHarness) stop(ctx context.Context, d *Daemon, in sessionStopInput) (protocol.SessionStopResult, error) {
	ls, info, name := in.ls, in.info, in.name
	// Serialize an explicit stop with automatic wake validation and launch.
	d.claudeStartMu.Lock()
	defer d.claudeStartMu.Unlock()
	kind, job := "", ""
	if p, ok := d.adapters["claude"].(EnterRefProvider); ok {
		kind, job = p.EnterRef(info.NativeID)
	}
	if kind != "bg" {
		return d.stopTerminalResult(ctx, in)
	}
	if job == "" && len(info.NativeID) >= 8 {
		job = info.NativeID[:8]
	}
	if job == "" || strings.HasPrefix(job, "-") {
		return protocol.SessionStopResult{}, errors.New("Claude background job ID is missing or invalid")
	}
	bin, err := d.harnessBinary("claude")
	if err != nil {
		return protocol.SessionStopResult{}, err
	}
	d.markOwnerStop(ls, true)
	d.afterClaudeStop(job)
	if err := exec.CommandContext(ctx, bin, "stop", job).Run(); err != nil {
		d.markOwnerStop(ls, false)
		return protocol.SessionStopResult{}, fmt.Errorf("Claude could not stop %s: %w", name, err)
	}
	return in.result, nil
}
