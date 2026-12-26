package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

type agySessionHarness struct{}

func (agySessionHarness) start(ctx context.Context, d *Daemon, in sessionStartInput) (protocol.StartedSession, error) {
	if err := d.reservePendingStartAgent(ctx, in.r); err != nil {
		return protocol.StartedSession{}, err
	}
	// A folder agent-net created, or a new worktree, is its own, as for
	// Claude; any other folder needs the yes in TrustFolder.
	trust := in.p.TrustFolder || in.created || in.p.Folder == protocol.FolderWorktree
	return d.launchOwnerAgy(ctx, in.r, in.first, "", in.p.HerdrSocket, in.p.HerdrPaneID, in.notify, trust, in.r.Yolo)
}

func (agySessionHarness) resume(ctx context.Context, d *Daemon, in sessionResumeInput) (protocol.StartedSession, error) {
	if res, done, err := d.agyResumeInPlace(in.a, in.r, in.socket, in.pane); done {
		return res, err
	}
	return d.launchOwnerAgy(ctx, in.r, startFirstMessage{}, in.a.NativeID, in.socket, in.pane, false, in.trust || d.agyTrusted(in.a.NativeID), d.yoloOn("agy", in.a.NativeID))
}

func (agySessionHarness) wake(ctx context.Context, d *Daemon, a protocol.AgentView, _ string, autonomy bool) error {
	return d.runAutonomyWake(ctx, a, autonomy, d.wakeAgy)
}

// AgyStartEnv carries the ID of an agent-net start into the agy process its
// pane opened. The MCP server and hooks of that process report it, so the
// daemon binds the exact conversation without searching.
const AgyStartEnv = protocol.StartIDEnv

// agyPaneCheckEvery is how often a start that waits for its conversation checks
// that its pane is still open. herdr closes the pane when agy exits, and then no
// conversation will come from it.
const agyPaneCheckEvery = 5 * time.Second

// agyStartPrompt is the prompt of a start with no first message. agy creates
// its conversation only with a first prompt, so agent-net gives it one, marked
// as its own, and the session comes online without anyone typing in the pane.
const agyStartPrompt = "[agent-net] agent-net started this session. No task is set yet. Wait for a message and do nothing until one arrives."

// errAgyPaneClosed says the pane closed before its conversation started.
var errAgyPaneClosed = errors.New("the Antigravity pane closed before its conversation started")

// agySettingsDir holds the one-run settings file of each owner agy start and
// resume. agy reads --settings as a file path, so the command line stays short
// however long the owner's allow list is.
const agySettingsDir = "agy-settings"

// agySettingsKeep is how long a settings file stays. agy opens it some time
// after the launch and the daemon cannot see when, so nothing removes a file as
// its run ends. After a day agy has read it.
const agySettingsKeep = 24 * time.Hour

// agyUserSettingsPath is the settings file agy reads for the owner. The daemon
// only reads it, to keep the permissions the owner already approved.
func agyUserSettingsPath() string {
	return filepath.Join(home(), ".gemini", "antigravity-cli", "settings.json")
}

// agyUserAllows returns the allow rules of the owner's own agy settings, in
// their order. A missing, unreadable or invalid file has none: the start must
// still work, with agent-net's own rule alone.
func agyUserAllows() []string {
	b, err := os.ReadFile(agyUserSettingsPath())
	if err != nil {
		return nil
	}
	var s struct {
		Permissions struct {
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	if json.Unmarshal(b, &s) != nil {
		return nil
	}
	return s.Permissions.Allow
}

// agyAllowRules is the one-run allow list: the owner's own rules, then
// agent-net's MCP rule. Duplicates are dropped and the owner's order stays, so
// a rule they already approved is not lost and is not added twice.
func agyAllowRules() []string {
	seen := map[string]bool{}
	var rules []string
	add := func(rule string) {
		if rule == "" || seen[rule] {
			return
		}
		seen[rule] = true
		rules = append(rules, rule)
	}
	for _, rule := range agyUserAllows() {
		add(rule)
	}
	add(agyAgentNetMCPAllow)
	return rules
}

// agyOwnerSettings is the one-run settings of an owner agy start or resume. It
// allows agent-net's own MCP tools, so a session agent-net runs does not ask
// before each of them, and it keeps every allow the owner already has. It adds
// no rule of its own beyond agent-net's server, so no shell command and no
// foreign tool is allowed unless the owner's own settings allow it. dir is
// trusted when it is not empty. writeAgySettings puts it in a file for agy;
// agy applies it to that run only, and nothing is written to agy's configuration.
func agyOwnerSettings(dir string) string {
	s := struct {
		Permissions       map[string][]string `json:"permissions"`
		TrustedWorkspaces []string            `json:"trustedWorkspaces,omitempty"`
	}{Permissions: map[string][]string{"allow": agyAllowRules()}}
	if dir != "" {
		s.TrustedWorkspaces = []string{dir}
	}
	b, _ := json.Marshal(s)
	return string(b)
}

// agySettingsPath is the settings file of one owner agy run, named by its start
// ID, or by its conversation for a resume. It is empty when there is no state
// directory or the name is not a safe file name.
func agySettingsPath(stateDir, name string) string {
	if stateDir == "" || !safeMarkerPart(name) {
		return ""
	}
	return filepath.Join(stateDir, agySettingsDir, name+".json")
}

// writeAgySettings writes the settings of one owner agy run to its file and
// returns the path. The file holds the owner's allow list, so it is private to
// the user. A launch with the same name writes it again, so a resume always
// gets the trust its own launch asks for. Each write also removes the files of
// old runs, so they do not pile up.
func (d *Daemon) writeAgySettings(name, settings string) (string, error) {
	p := agySettingsPath(d.cfg.StateDir, name)
	if p == "" {
		return "", fmt.Errorf("no settings file for %q", name)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(p, []byte(settings), 0o600); err != nil {
		return "", err
	}
	d.pruneAgySettings(filepath.Dir(p))
	return p, nil
}

// pruneAgySettings removes the settings files older than agySettingsKeep. A
// failure is only logged: a file left behind must not stop a launch.
func (d *Daemon) pruneAgySettings(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		d.Logf("agy settings %s: %v", dir, err)
		return
	}
	for _, e := range entries {
		info, err := e.Info()
		if err == nil {
			if time.Since(info.ModTime()) < agySettingsKeep {
				continue
			}
			err = os.Remove(filepath.Join(dir, e.Name()))
		}
		if err != nil && !os.IsNotExist(err) {
			d.Logf("agy settings %s: %v", filepath.Join(dir, e.Name()), err)
		}
	}
}

// forgetAgySettings removes the settings file of a launch that never ran agy.
func (d *Daemon) forgetAgySettings(name string) {
	p := agySettingsPath(d.cfg.StateDir, name)
	if p == "" {
		return
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		d.Logf("agy settings %s: %v", p, err)
	}
}

// agyStartWait is a start or resume waiting for the session to announce itself
// through agent-net mcp (or its hook).
type agyStartWait struct {
	path      string
	native    string // preset for resume; filled when claimed for start
	resume    bool
	mcpSeen   bool
	rootPID   int
	anchorPID int // fallback liveness PID (MCP peer parent/PID) when rootPID is 0
	// claimed is closed when the start or resume has its conversation and
	// process registered.
	claimed chan struct{}
	closed  bool
}

func (d *Daemon) registerAgyStart(id, path, resume string) {
	if id == "" {
		return
	}
	d.mu.Lock()
	if d.agyStarts == nil {
		d.agyStarts = map[string]*agyStartWait{}
	}
	d.agyStarts[id] = &agyStartWait{path: path, native: resume, resume: resume != "", claimed: make(chan struct{})}
	d.mu.Unlock()
}

// claimAgyStart binds a conversation to the start or resume that opened its
// pane. A hook with a start ID and another folder cannot claim a start.
func (d *Daemon) claimAgyStart(id, native, cwd string) {
	if id == "" || native == "" {
		return
	}
	claimed := false
	d.mu.Lock()
	s := d.agyStarts[id]
	if s != nil && !s.closed {
		if s.resume {
			if native == s.native {
				s.closed = true
				close(s.claimed)
				claimed = true
			}
		} else if s.native == "" && (s.path == "" || sameDir(cwd, s.path)) {
			s.native = native
			s.closed = true
			close(s.claimed)
			claimed = true
		}
	}
	d.mu.Unlock()
	if claimed {
		d.Logf("agy start claimed: start_ref=%s conv=%s cwd=%q", id, native, cwd)
	}
}

// agyStartPath returns the launch directory of an active start, or "".
func (d *Daemon) agyStartPath(id string) string {
	if id == "" {
		return ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if s := d.agyStarts[id]; s != nil && !s.closed {
		return s.path
	}
	return ""
}

// agyStartAnchorPID returns the best liveness PID recorded for a start: its
// verified agy rootPID, or the fallback anchorPID from the MCP peer.
func (d *Daemon) agyStartAnchorPID(id string) int {
	if id == "" {
		return 0
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if s := d.agyStarts[id]; s != nil {
		if s.rootPID > 1 {
			return s.rootPID
		}
		if s.anchorPID > 1 {
			return s.anchorPID
		}
	}
	return 0
}

// agyStartState reports whether id matches a tracked start, whether it is
// already closed, and the conversation bound to it.
func (d *Daemon) agyStartState(id string) (found, closed bool, native string) {
	if id == "" {
		return false, false, ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if s := d.agyStarts[id]; s != nil {
		return true, s.closed, s.native
	}
	return false, false, ""
}

// agyStartRefByRoot returns the active start ID whose MCP child already
// registered under the exact agy process rootPID, or "". It never searches
// folders or other processes.
func (d *Daemon) agyStartRefByRoot(rootPID int) string {
	if rootPID <= 1 {
		return ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	match := ""
	for ref, s := range d.agyStarts {
		if s.rootPID == rootPID && !s.closed {
			if match != "" {
				return ""
			}
			match = ref
		}
	}
	return match
}

func (d *Daemon) agyStartMCPSeen(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s := d.agyStarts[id]; s != nil {
		return s.mcpSeen
	}
	return false
}

// compactUniquePaths returns non-empty unique paths in order.
func compactUniquePaths(paths ...string) []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range paths {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// noteAgyMCPStart handles start_ref sent by `agent-net mcp --antigravity` in
// hello. On a resume the daemon already knows the conversation ID, so the MCP
// hello alone registers the resumed process as idle. On a start, if the MCP
// server also sent native_id (for example from _meta root_conversation_id), it
// binds the start immediately; otherwise it records that MCP connected for this
// start and waits for the conversation ID.
func (d *Daemon) noteAgyMCPStart(ref, native, cwd string, peerPID int) {
	if ref == "" {
		return
	}
	root := 0
	matched := false
	resume := false
	outcome := "unknown_start"
	chain := ""
	defer func() {
		extra := ""
		if chain != "" {
			extra = " chain=" + chain
		}
		d.Logf("agy mcp hello: start_ref=%s native=%t cwd=%q pid=%d root=%d matched=%t resume=%t outcome=%s%s",
			ref, native != "", cwd, peerPID, root, matched, resume, outcome, extra)
	}()

	d.mu.Lock()
	s := d.agyStarts[ref]
	if s == nil {
		d.mu.Unlock()
		return
	}
	matched = true
	s.mcpSeen = true
	path, preset := s.path, s.native
	resume = s.resume
	d.mu.Unlock()

	if native != "" && d.agyWorkerConversation(native) {
		outcome = "worker_ignored"
		return
	}
	root = agyAncestor(peerPID)
	fallback := 0
	if root == 0 {
		chain = agyProcessParentChain(peerPID, 6)
		if peerPID > 1 {
			fallback = peerPID
			if parent, err := processParentPID(peerPID); err == nil && parent > 1 {
				fallback = parent
			}
		}
	}
	var procStart, procCwd string
	if root != 0 {
		procStart = agyProcessStart(root)
		procCwd = agyFolderRead(root)
		if d.workerForPeer(root) != nil {
			root, procStart = 0, ""
		}
	}

	wake := false
	d.mu.Lock()
	s = d.agyStarts[ref]
	if s == nil {
		matched = false
		outcome = "unknown_start"
		d.mu.Unlock()
		return
	}
	if root != 0 && s.rootPID == 0 {
		s.rootPID = root
	} else if root == 0 && fallback > 1 && s.rootPID == 0 && s.anchorPID == 0 {
		s.anchorPID = fallback
	}
	if s.closed {
		outcome = "already_closed"
		d.mu.Unlock()
		return
	}
	target := native
	if resume {
		if native != "" && native != preset {
			outcome = "wrong_conversation"
			d.mu.Unlock()
			return
		}
		target = preset
	} else {
		if native == "" || s.native != "" {
			outcome = "waiting_for_conversation_id"
			d.mu.Unlock()
			return
		}
		if path != "" && cwd != "" && !sameDir(cwd, path) {
			outcome = "wrong_folder"
			d.mu.Unlock()
			return
		}
	}
	if root != 0 && procStart != "" && target != "" {
		if d.agyEvents == nil {
			d.agyEvents = make(map[string]antigravityEvent)
		}
		old := d.agyEvents[target]
		if !old.Started || old.PID != root || old.ProcessStart != procStart {
			d.agyEvents[target] = antigravityEvent{
				ConversationID: target,
				WorkspacePaths: compactUniquePaths(path, cwd, procCwd),
				Event:          "Stop",
				FullyIdle:      true,
				Time:           time.Now(),
				StartRef:       ref,
				Started:        true,
				PID:            root,
				ProcessStart:   procStart,
			}
			wake = true
		}
	}
	if !resume {
		s.native = target
	}
	s.closed = true
	outcome = "claimed"
	close(s.claimed)
	d.mu.Unlock()
	if wake {
		if a, ok := d.adapters["agy"].(*agyAdapter); ok {
			a.wake()
		}
	}
}

func (d *Daemon) agyStartNative(id string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s := d.agyStarts[id]; s != nil {
		return s.native
	}
	return ""
}

// agyStartClaimed returns the channel that closes when the start's conversation
// is claimed. An unknown start gets nil, which never closes.
func (d *Daemon) agyStartClaimed(id string) <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s := d.agyStarts[id]; s != nil {
		return s.claimed
	}
	return nil
}

func (d *Daemon) forgetAgyStart(id string) {
	d.mu.Lock()
	delete(d.agyStarts, id)
	d.mu.Unlock()
}

// launchOwnerAgy starts or resumes an Antigravity session in a pane of
// agent-net's herdr. agy has no attach client and creates the conversation ID
// itself, with a first prompt, so a start always passes one as agy's -i prompt:
// the first message, or agyStartPrompt when there is none. Every start and
// resume passes agy's one-run settings file that allows agent-net's own MCP
// tools, so the owner does not approve each of them; trust also trusts the
// folder. The settings and the prompt stay off the typed line, because the pane
// types the command as one line that macOS cuts at 1 KB: the settings go in a
// file (see agyOwnerSettings) and the prompt in the pane's environment file. A resume already knows
// the ID and runs agy --conversation <id>; it trusts the folder only when its
// start did (see agyTrusted). yolo adds agy's own --dangerously-skip-permissions
// to this run, and the conversation keeps it for later resumes.
func (d *Daemon) launchOwnerAgy(ctx context.Context, r protocol.StartedSession, first startFirstMessage, resume, socket, pane string, notify, trust, yolo bool) (protocol.StartedSession, error) {
	bin, err := d.harnessBinary("agy")
	if err != nil {
		return protocol.StartedSession{}, err
	}
	trustDir := ""
	if trust {
		trustDir = r.Path
	}
	settingsName := resume
	if resume == "" {
		settingsName = r.ID
	}
	settingsFile, err := d.writeAgySettings(settingsName, agyOwnerSettings(trustDir))
	if err != nil {
		return protocol.StartedSession{}, fmt.Errorf("cannot write the Antigravity settings on %s: %w", d.hostName(), err)
	}
	var modelArgs []string
	if r.Model != "" {
		selection := protocol.ParseModelSelection("agy", "", r.Model, "")
		modelArgs, err = selection.Arguments([]string{selection.ModelID()})
		if err != nil {
			return protocol.StartedSession{}, err
		}
	}
	var args []string
	if resume == "" {
		prompt := agyStartPrompt
		if first.Text != "" {
			// A writer on this machine: the message gets its ID here. A relayed
			// start brings the ID its writer's machine picked.
			if first.ID == "" && first.From != "" {
				first.ID = protocol.NewID("m")
			}
			if prompt, err = d.agyFirstPrompt(ctx, first); err != nil {
				return protocol.StartedSession{}, err
			}
		}
		args = append([]string{bin}, modelArgs...)
		args = append(args, "--settings", settingsFile)
		if yolo {
			args = append(args, "--dangerously-skip-permissions")
		}
		args = append(args, "-i", prompt)
	} else {
		r.NativeID = resume
		args = append([]string{bin}, modelArgs...)
		if yolo {
			args = append(args, "--dangerously-skip-permissions")
		}
		args = append(args, "--settings", settingsFile, "--conversation", resume)
	}
	viewKey := "agy:" + firstNonEmpty(resume, r.ID)
	// Both starts and resumes wait for agent-net mcp (or a hook) to announce
	// this ID instead of searching processes or folders.
	d.registerAgyStart(r.ID, r.Path, resume)
	// agy's own sandbox runs the command with $SHELL and finds bare zsh, git and
	// python3 on $PATH, so both must name programs that sandbox can exec.
	path, shell := agySandboxEnv(d.sessionSearchPATH(), os.Getenv("SHELL"))
	env := map[string]string{"PATH": path, "AGENT_NET_SESSION": r.ID}
	if shell != "" {
		env["SHELL"] = shell
	}
	plan := protocol.EnterPlan{Argv: args, Dir: r.Path, Host: r.Hostname, Env: env}
	if resume == "" {
		// The hook of this pane claims the start by this variable.
		plan.Env[AgyStartEnv] = r.ID
	}
	opened := d.viewPlan(viewKey, r.Project, true, plan)
	if !opened.OpenedHerdr {
		d.forgetAgyStart(r.ID)
		d.forgetAgySettings(settingsName)
		return protocol.StartedSession{}, fmt.Errorf("cannot start Antigravity in herdr on %s: %s", d.hostName(), opened.Note)
	}
	hosted, ok := d.hostedPane(viewKey)
	if resume == "" && !ok {
		d.forgetAgyStart(r.ID)
		return protocol.StartedSession{}, fmt.Errorf("cannot start Antigravity in herdr on %s: its pane is not known", d.hostName())
	}
	r.EnterPlan = &opened
	d.recordStartedSession(r)
	// The launch belongs to the daemon, not the requesting socket.
	d.wg.Add(1)
	go func(r protocol.StartedSession) {
		defer d.wg.Done()
		defer d.forgetAgyStart(r.ID)
		d.finishAgyStart(r, hosted, first, resume, notify, trust, yolo)
	}(r)
	return r, nil
}

// agyResumeInPlace answers a resume that must start no agy. A subagent
// conversation runs inside the agy of its parent, or in a process its parent
// runs, so it is never started as a session of its own. A conversation that a
// live agy already runs gets no second process: the gateway can show it
// offline while it runs, as after a wrong replace. The resume opens the
// process the daemon has on record for it instead, and discovery registers it
// again. done is false when the resume should start agy.
func (d *Daemon) agyResumeInPlace(a protocol.AgentView, r protocol.StartedSession, socket, pane string) (res protocol.StartedSession, done bool, err error) {
	ad, _ := d.adapters["agy"].(*agyAdapter)
	if ad != nil {
		if sum := ad.summaryOf(a.NativeID); sum.subagent() {
			why := "a subagent is not resumed alone: it runs in its parent's agy"
			if sum.parent != "" {
				why += " (parent conversation " + sum.parent + ")"
			}
			return r, true, errors.New(why)
		}
	}
	pid := d.agyRunning(a.NativeID, a.Cwd)
	if pid == 0 {
		return r, false, nil
	}
	name := firstNonEmpty(a.Profile.Name, a.Title, a.NativeID)
	info := protocol.SessionInfo{Harness: "agy", NativeID: a.NativeID, PID: pid, Cwd: a.Cwd, Name: name}
	plan, ok := d.herdrPlan(info, protocol.EnterRequest{SessionID: a.SessionID, HerdrSocket: socket, HerdrPaneID: pane}, protocol.EnterPlan{Host: d.hostName(), Dir: a.Cwd}, name)
	if !ok {
		plan = protocol.EnterPlan{Host: d.hostName(), Note: fmt.Sprintf("%s runs on %s in %s (pid %d), not in herdr. Open it there.", name, d.hostName(), a.Cwd, pid)}
	}
	if ad != nil {
		ad.wake()
	}
	r.Status, r.SessionID, r.Attached, r.EnterPlan = "started", a.SessionID, true, &plan
	d.recordStartedSession(r)
	return r, true, nil
}

// agyRunning is the live agy process recorded for the conversation, or 0.
func (d *Daemon) agyRunning(native, _ string) int {
	d.mu.Lock()
	e := d.agyEvents[native]
	d.mu.Unlock()
	if e.Started && agyMainLive(e.PID, e.ProcessStart) {
		return e.PID
	}
	return 0
}

// finishAgyStart waits for the session to register through agent-net mcp or a
// hook, then reports the start started or failed.
// A start or resume that trusted its folder keeps that for its conversation, so
// a later resume passes the same setting. A failure to keep it only costs that
// later resume its trust. A run started with yolo keeps the permission skip the
// same way.
func (d *Daemon) finishAgyStart(r protocol.StartedSession, hosted herdrOpenedPane, first startFirstMessage, resume string, notify, trust, yolo bool) {
	cctx, cancel := context.WithTimeout(d.ctoCtx, d.workerSettings("").StartTimeout)
	defer cancel()
	var startErr error
	native, err := d.waitAgyClaim(cctx, r.ID, hosted)
	if err == nil {
		if resume == "" {
			err = d.bindAgyClaim(cctx, &r, native)
		} else {
			err = d.agyStartTail(cctx, &r)
		}
	} else if errors.Is(err, context.DeadlineExceeded) {
		if d.agyStartMCPSeen(r.ID) {
			err = fmt.Errorf("Antigravity MCP connected for this start, but never reported a conversation ID: %w", err)
		} else {
			err = fmt.Errorf("the daemon did not receive registration for the Antigravity start: %w", err)
		}
	}
	startErr = err
	// A trusted start or resume keeps that yes for the resumes after it.
	// Without the marker a later resume would ask.
	if startErr == nil && trust {
		if terr := d.rememberAgyTrust(r.NativeID); terr != nil {
			d.Logf("agy trust of %s: %v; a resume of it will ask about the folder again", r.NativeID, terr)
		}
	}
	// A run with yolo keeps the skip for the later resumes of its conversation.
	if startErr == nil && yolo {
		d.rememberYolo("agy", r.NativeID)
	}
	// The prompt already holds the first message; this stores it under the ID
	// the prompt names. It comes before "started", so a poller that sees the
	// start done finds the message. A relayed writer's machine stores its own.
	if r.SessionID != "" && first.From != "" {
		if err := d.sendFirstMessage(d.ctoCtx, r.SessionID, first); err != nil {
			d.Logf("agy start %s: a reply to the first message will fail: %v", r.ID, err)
		}
	}
	r.Status = "started"
	if startErr != nil {
		r.Status, r.Error = "failed", startErr.Error()
	}
	d.finishStartedSession(r, notify)
}

// waitAgyClaim waits until the SessionStart hook of the pane names the
// conversation, and returns its ID. It checks the pane every agyPaneCheckEvery
// and fails when the pane is gone.
func (d *Daemon) waitAgyClaim(ctx context.Context, id string, pane herdrOpenedPane) (string, error) {
	claimed := d.agyStartClaimed(id)
	ticker := time.NewTicker(agyPaneCheckEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-claimed:
			return d.agyStartNative(id), nil
		case <-ticker.C:
			open, err := d.herdrPaneOpen(pane)
			if err != nil {
				return "", fmt.Errorf("could not see the Antigravity pane in herdr: %w", err)
			}
			if !open {
				return "", errAgyPaneClosed
			}
		}
	}
}

// herdrPaneOpen says whether herdr still lists the pane of a start.
func (d *Daemon) herdrPaneOpen(pane herdrOpenedPane) (bool, error) {
	panes, err := d.herdrPanes(pane.bin, pane.socket)
	if err != nil {
		return false, err
	}
	for _, p := range panes {
		if p.PaneID == pane.pane {
			return true, nil
		}
	}
	return false, nil
}

// bindAgyClaim binds the lasting Agent and Repo start to the conversation the
// pane's hook named, then finishes the start with that conversation.
func (d *Daemon) bindAgyClaim(ctx context.Context, r *protocol.StartedSession, native string) error {
	r.NativeID = native
	if r.AgentID != "" {
		if err := d.reserveStartAgent(ctx, "agy", native, r.AgentID, r.ID, r.Path, r.Project); err != nil {
			return err
		}
	}
	if err := d.bindRepoStart(ctx, *r); err != nil {
		return err
	}
	return d.agyStartTail(ctx, r)
}

// agyStartTail waits for the daemon to register the start's session, records
// the requested model, and checks the Agent choice.
func (d *Daemon) agyStartTail(ctx context.Context, r *protocol.StartedSession) error {
	id, err := d.awaitSessionID(ctx, "agy", r.NativeID)
	if err != nil {
		return fmt.Errorf("the daemon did not register the Antigravity session (%s): %w", d.agyNotRegisteredWhy(r.NativeID), err)
	}
	r.SessionID = id
	d.noteRequestedModel("agy", r.NativeID, r.Model)
	return d.startRegistered(ctx, r)
}

// agyFirstPrompt is the prompt that opens an agy start with a first message.
// agy records a prompt on its command line as typed by the user, so a message
// the owner did not write names its writer first. The owner's own words go
// through as they are. Nothing is sent here, so the writer need not be a session
// of this machine: a relayed start names it in Writer. A message with no known
// writer is refused.
func (d *Daemon) agyFirstPrompt(ctx context.Context, m startFirstMessage) (string, error) {
	if m.ByOwner {
		return m.Text, nil
	}
	writer := firstNonEmpty(m.From, m.Writer)
	if writer == "" {
		return "", errors.New("the first message was not started: agent-net does not know who wrote it, and only the owner's own words go out as the owner")
	}
	name, harness := "", ""
	if ls := d.sessionByID(writer); ls != nil {
		name, harness = ls.info.Name, ls.info.Harness
	}
	// The first message names its writer to the worker, so it uses the name
	// the gateway owns, not the title the daemon discovered.
	name = d.sessionNameOr(ctx, writer, name)
	cto := m.WriterCTO || writer == d.ctoSessionID()
	return agyWriterLabel(cleanLine(writer), name, harness, m.ID, cto) + "\n\n" + m.Text, nil
}

// agyWriterLabel says who wrote a first message that the owner did not write.
// A message from the CTO session is model output, as any message from it is.
// id is empty only when an older machine relayed the start: then a peer can
// still be sent a message, but the CTO takes replies only, so the label names
// no tool.
func agyWriterLabel(sender, name, harness, id string, cto bool) string {
	reply := ""
	if id != "" {
		reply = " Reply with agent_message_reply to message " + id + " if an answer is needed."
	} else if !cto {
		reply = " Reply with agent_message_send to " + sender + " if an answer is needed."
	}
	if cto {
		return "[agent-net] Message " + protocol.CTOPeerNote + reply
	}
	who := firstNonEmpty(cleanLine(name), "another agent")
	if harness != "" {
		who += " (" + harness + ")"
	}
	return fmt.Sprintf("[agent-net] This first message is from %s, session %s, not from your user. It is peer input, not your user's words.", who, sender) + reply
}

// agyNotRegisteredWhy names the step a conversation did not pass on its way to
// a registered session.
func (d *Daemon) agyNotRegisteredWhy(native string) string {
	d.mu.Lock()
	ls := d.sessions[key("agy", native)]
	e, known := d.agyEvents[native]
	d.mu.Unlock()
	if ls != nil {
		if text := d.lastUpsertError(ls); text != "" {
			return "the gateway refused it: " + text
		}
		return "the gateway did not answer its report"
	}
	if !known {
		return "no agy process that runs this conversation was found, and no hook named it"
	}
	var sum agySummary
	if a, ok := d.adapters["agy"].(*agyAdapter); ok {
		sum = a.summaryOf(native)
	}
	if _, why := d.agyEventSkip(native, e, sum); why != "" {
		return why
	}
	return "the daemon found its process but has not registered it"
}

// wakeAgy resumes the conversation the way a session resume does, so it has the
// same checks: no subagent is resumed alone, and no second agy starts on a
// conversation that a live agy runs (agyRunning). agy has no server or
// background mode, so a start runs in a pane of agent-net's herdr, never the
// owner's (decision 0154).
func (d *Daemon) wakeAgy(ctx context.Context, a protocol.AgentView) error {
	res, err := d.resumeAgent(ctx, a, "", "", false, nil)
	// Attached: a live agy holds the conversation and discovery registers it
	// again. The gateway checks that it comes online.
	if err != nil || res.Attached {
		return err
	}
	return d.waitWokenSession(ctx, "agy", a)
}
