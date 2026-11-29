package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/niparis/agent-net/internal/claudetrust"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

// localRoleLaunchKey marks a context created by the local daemon's managed role
// engine (role_session.go). Only calls carrying this marker may attach the
// privileged CTO MCP profile; untrusted socket, peer or relayed callers cannot.
type localRoleLaunchKey struct{}

func withLocalRoleLaunch(ctx context.Context) context.Context {
	return context.WithValue(ctx, localRoleLaunchKey{}, true)
}

func isLocalRoleLaunch(ctx context.Context) bool {
	ok, _ := ctx.Value(localRoleLaunchKey{}).(bool)
	return ok
}

// localOnlyStartOption names the first session_start option that only local
// daemon role launches may set, or "" when the request sets none of them.
func localOnlyStartOption(p protocol.SessionStartRequest) string {
	switch {
	case p.MCPProfile == string(toolcatalog.RoleCTO):
		return "mcp_profile cto"
	case p.FullPower:
		return "full_power"
	case len(p.RoleSkills) > 0:
		return "role_skills"
	case p.InitialPrompt != "":
		return "initial_prompt"
	}
	return ""
}

// validateRoleStartOptions enforces the local-only role option boundary at the
// session_start entry points: mcp_profile cto, full_power, role_skills and
// initial_prompt are refused for socket, peer and relayed callers.
func validateRoleStartOptions(ctx context.Context, p protocol.SessionStartRequest) error {
	switch p.MCPProfile {
	case "", string(toolcatalog.RoleAgent), string(toolcatalog.RoleCTO):
	default:
		return fmt.Errorf("unknown mcp_profile %q", p.MCPProfile)
	}
	if option := localOnlyStartOption(p); option != "" && !isLocalRoleLaunch(ctx) {
		return fmt.Errorf("%s is reserved for local daemon role launches", option)
	}
	return nil
}

// roleInstructionsBlock builds the composed system/developer instruction block
// from a role's InitialPrompt and RoleSkills. The prompt goes in as the role
// wrote it, so a role's launch carries exactly its own text.
func roleInstructionsBlock(initialPrompt string, skills []string) string {
	var parts []string
	if strings.TrimSpace(initialPrompt) != "" {
		parts = append(parts, initialPrompt)
	}
	var names []string
	for _, s := range skills {
		if s = strings.TrimSpace(s); s != "" {
			names = append(names, s)
		}
	}
	if len(names) > 0 {
		parts = append(parts, "Assigned role skills: "+strings.Join(names, ", "))
	}
	return strings.Join(parts, "\n\n")
}

// Composable role sessions (decision 0203). Every managed role declares a
// roleSpec and shares this lifecycle engine on top of sessionStart, without
// role-specific branches inside the engine.

const (
	defaultRoleLoopEvery  = time.Minute
	defaultRoleStartRetry = 10 * time.Minute
)

// roleStatus is the current gateway state of a role session.
type roleStatus struct {
	SessionID string
	Online    bool
	Cleared   bool
}

// roleSpec describes a composable managed role session. Roles differ only in
// their MCP access profile, initial prompt, skills, folder, model list, status
// check and gateway pin.
type roleSpec struct {
	Name          string
	ErrorLabel    string
	LogPrefix     string
	MCPProfile    toolcatalog.Role
	AutoMemoryOff bool
	FullPower     bool
	Folder        func() string
	InitialPrompt string
	FirstMessage  string
	Skills        []string
	LoopEvery     time.Duration
	RetryAfter    time.Duration
	ShouldRun     func() bool
	Starting      *atomic.Bool
	Status        func(context.Context) (roleStatus, error)
	// Pick chooses the harness and model for a start. When nil, the engine
	// asks the gateway's 0162 gate via pickRoleOnMachine for spec.Name.
	Pick func(context.Context) (protocol.RolePickResult, error)
	// ConfigureStart lets a role set extra SessionStartRequest fields before
	// launch (the chief sets Chief: true so the gateway pins it as the chief).
	ConfigureStart func(*protocol.SessionStartRequest, protocol.RolePickResult)
	Pin            func(ctx context.Context, sessionID string) error
}

// claudeStartInput is the Claude launch options the role declares. The start
// path fills in the name, resume, model and first message.
func (s roleSpec) claudeStartInput() claudeStartInput {
	return claudeStartInput{
		MCPProfile:    s.MCPProfile,
		AutoMemoryOff: s.AutoMemoryOff,
		FullPower:     s.FullPower,
		InitialPrompt: s.InitialPrompt,
		RoleSkills:    s.Skills,
	}
}

func (s roleSpec) logPrefix() string {
	if s.LogPrefix != "" {
		return s.LogPrefix
	}
	return s.Name
}

func (s roleSpec) errorLabel() string {
	if s.ErrorLabel != "" {
		return s.ErrorLabel
	}
	return "the " + s.Name
}

type roleLoopState struct {
	failedAt time.Time
}

func (s *roleLoopState) step(ctx context.Context, d *Daemon, spec roleSpec, now time.Time) {
	if spec.ShouldRun != nil && !spec.ShouldRun() {
		return
	}
	retry := spec.RetryAfter
	if retry <= 0 {
		retry = defaultRoleStartRetry
	}
	if !s.failedAt.IsZero() && now.Sub(s.failedAt) < retry {
		return
	}
	s.failedAt = time.Time{}
	if err := d.ensureRoleSession(ctx, spec); err != nil {
		s.failedAt = now
		d.Logf("%s.start failed: %v", spec.logPrefix(), err)
	}
}

// runRoleLoop keeps a managed role session running by checking on spec's
// cadence and backing off after a failed start.
func (d *Daemon) runRoleLoop(ctx context.Context, spec roleSpec) {
	every := spec.LoopEvery
	if every <= 0 {
		every = defaultRoleLoopEvery
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	var state roleLoopState
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		state.step(ctx, d, spec, time.Now())
	}
}

// ensureRoleSession starts the role described by spec when no session is
// pinned, or when the pinned session is offline on a harness that cannot be
// woken. An online session, a cleared role, or an offline session on a
// wakeable harness is left alone.
func (d *Daemon) ensureRoleSession(ctx context.Context, spec roleSpec) error {
	if spec.Starting != nil {
		if !spec.Starting.CompareAndSwap(false, true) {
			return nil
		}
		defer spec.Starting.Store(false)
	}
	if spec.Status == nil {
		return fmt.Errorf("%s status check is not configured", spec.Name)
	}
	st, err := spec.Status(ctx)
	if err != nil {
		return err
	}
	if st.SessionID == "" && st.Cleared {
		return nil
	}
	if st.SessionID != "" {
		if st.Online {
			return nil
		}
		if a, err := d.agentView(ctx, st.SessionID); err == nil && protocol.WakeHarness(a.Harness) {
			return nil
		}
	}
	pick, err := d.pickRoleForSpec(ctx, spec)
	if err != nil {
		return fmt.Errorf("%s model: %w", spec.Name, err)
	}
	dir := ""
	if spec.Folder != nil {
		dir = spec.Folder()
	}
	if dir != "" {
		if _, err := os.Stat(dir); err == nil && pick.Harness == "claude" {
			// A folder agent-net made before is trusted for Claude only when
			// an earlier run used Claude. Trusting it again is safe: it is ours.
			if err := claudetrust.Set(dir); err != nil {
				return fmt.Errorf("trust %s folder: %w", spec.errorLabel(), err)
			}
		}
	}
	req := protocol.SessionStartRequest{
		Path:          dir,
		Create:        true,
		NodeID:        d.cfg.NodeID,
		Harness:       pick.Harness,
		Model:         pick.Model,
		MCPProfile:    string(spec.MCPProfile),
		AutoMemoryOff: spec.AutoMemoryOff,
		FullPower:     spec.FullPower,
		InitialPrompt: spec.InitialPrompt,
		RoleSkills:    spec.Skills,
		FirstMessage:  spec.FirstMessage,
	}
	if spec.ConfigureStart != nil {
		spec.ConfigureStart(&req, pick)
	}
	started, err := d.sessionStart(withLocalRoleLaunch(ctx), req)
	if err != nil {
		return err
	}
	if started, err = d.waitRoleStarted(ctx, spec.errorLabel(), started); err != nil {
		return err
	}
	if spec.Pin != nil {
		if err := spec.Pin(ctx, started.SessionID); err != nil {
			return fmt.Errorf("pin %s: %w", spec.errorLabel(), err)
		}
	}
	d.Logf("%s.start harness=%s model=%s session=%s", spec.logPrefix(), pick.Harness, pick.Model, started.SessionID)
	return nil
}

func (d *Daemon) pickRoleForSpec(ctx context.Context, spec roleSpec) (protocol.RolePickResult, error) {
	if spec.Pick != nil {
		return spec.Pick(ctx)
	}
	return d.pickRoleOnMachine(ctx, spec.Name, d.cfg.NodeID, nil, protocol.RoleModel{}, false)
}

// roleHarnessMove is how a role moves to the harness its pick names. The
// role keeps its conversations; the engine runs the steps in order.
type roleHarnessMove struct {
	LogPrefix string
	// Current is the harness the role runs on now.
	Current string
	Pick    func(context.Context) (protocol.RolePickResult, error)
	// Save keeps a harness's conversation in the role's timeline.
	Save func(ctx context.Context, harness string) error
	// Handover writes the note that takes the role from one harness to
	// another.
	Handover func(ctx context.Context, from, to string) error
	// Switch makes a harness's stored conversation the current one. Clear
	// drops it, so the next start opens a new one.
	Switch func(harness string) error
	Clear  func(harness string) error
}

// pickRoleHarness asks the role's pick which harness and model may start,
// and moves the role onto it. A fallback to another harness saves the
// timeline and hands over like an owner switch, with the mechanical layer
// only: the old model has just failed (decision 0171). A save or handover
// that fails is logged, and the fallback goes on. When the pick asks for a
// new conversation, the current model failed a locked check: the role falls
// to its list with a new conversation, and the old one stays in the other
// harness. On the same harness the old one is saved first, so it stays in
// the timeline. Another harness's was saved when it was left.
func (d *Daemon) pickRoleHarness(ctx context.Context, m roleHarnessMove) (protocol.RolePickResult, error) {
	pick, err := m.Pick(ctx)
	if err != nil {
		return pick, err
	}
	if pick.Harness != m.Current {
		if err := m.Save(ctx, m.Current); err != nil {
			d.Logf("%s.fallback save harness=%s: %v", m.LogPrefix, m.Current, err)
		}
		if err := m.Handover(ctx, m.Current, pick.Harness); err != nil {
			d.Logf("%s.handover harness=%s to=%s: %v", m.LogPrefix, m.Current, pick.Harness, err)
		}
		if !pick.NewConversation {
			if err := m.Switch(pick.Harness); err != nil {
				return pick, err
			}
		}
	}
	if pick.NewConversation {
		if pick.Harness == m.Current {
			if err := m.Save(ctx, pick.Harness); err != nil {
				d.Logf("%s.fallback save harness=%s: %v", m.LogPrefix, pick.Harness, err)
			}
		}
		if err := m.Clear(pick.Harness); err != nil {
			return pick, err
		}
	}
	return pick, nil
}

// waitRoleStarted follows a local role start until it has a session ID or has failed.
func (d *Daemon) waitRoleStarted(ctx context.Context, label string, r protocol.StartedSession) (protocol.StartedSession, error) {
	ctx, cancel := context.WithTimeout(ctx, d.workerSettings("").StartTimeout)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		switch {
		case r.Status == "failed":
			return r, errors.New(label + " did not start: " + r.Error)
		case r.Status == "needs_trust" || r.Status == "needs_create":
			return r, errors.New(label + " did not start: " + r.Status)
		case r.Status == "started" && r.SessionID != "":
			return r, nil
		}
		select {
		case <-ctx.Done():
			return r, fmt.Errorf("%s did not register: %w", label, ctx.Err())
		case <-ticker.C:
		}
		next, err := d.sessionStartGetLocal(r.ID)
		if err != nil {
			return r, err
		}
		r = next
	}
}

// A role can keep its Claude session as a private background job that the
// daemon owns, rather than as an owner session the gateway lists (decision
// 0203, part 2C.6). The CTO is that role: its job is the root of the process
// tree cto-mcp admits (isCTOPeer), so the daemon must know its PID and process
// token. The engine below starts, keeps, adopts, binds and stops such a job for
// any claudeRoleJob, with no branch on the role's name. The launch itself is
// launchLocalRoleClaude in session_start.go.

// claudeRoleRuntime is the runtime record of a role's private Claude job. Its
// fields are guarded by the lock its claudeRoleJob names (cto.mu for the CTO).
// The process root and the starting flag are atomic. capMu guards the
// capability cache and the probes in flight. No probe runs while capMu is held.
type claudeRoleRuntime struct {
	root         atomic.Pointer[claudeRoleRoot]
	starting     atomic.Bool
	capMu        sync.Mutex
	gen          uint64
	token        string
	ref, model   string
	session      atomic.Pointer[string]
	capabilities map[string]claudeRoleCapability
	// capProbing has one entry per binary whose probe is running. The callers
	// that arrive meanwhile wait for it, so a binary is probed once at a time.
	capProbing map[string]chan struct{}
	restarted  bool
	// stopping holds the jobs whose stop runs outside the lock. Their process
	// and session file live until `claude stop` returns, and an adoption must
	// not bind them again in that time.
	stopping map[string]bool
}

func (c *claudeRoleRuntime) setSession(id string) { c.session.Store(&id) }

func (c *claudeRoleRuntime) sessionID() string {
	if id := c.session.Load(); id != nil {
		return *id
	}
	return ""
}

type claudeRoleCapability struct {
	mtime time.Time
	err   error
}

// claudeRoleRoot is the process that roots a role's Claude job. The token
// tells a reused PID from the process that was bound.
type claudeRoleRoot struct {
	pid   int
	token string
}

// claudeRoleJob is a role whose Claude session runs as a private background
// job. Everything but Spec is fixed: Spec builds the launch options, and it
// may read the gateway, so the engine calls it only for a launch.
type claudeRoleJob struct {
	// Name is the background job's name. It marks the role's job, so a job of
	// that name in Dir is the one to adopt after a daemon restart.
	Name string
	// Dir is the private folder the job runs in. Its transcript lives there,
	// so it must not change.
	Dir string
	// Skills is the graph node the launch takes its skills from.
	Skills skillNode
	// Label names the job in errors, such as "CTO Claude".
	Label string
	// LogPrefix starts the job's log lines, such as "cto".
	LogPrefix string
	// RestartNotice is logged and shown when Claude Code closed the old
	// conversation and the engine started a new one.
	RestartNotice string
	Spec          func(context.Context) roleSpec
	State         *claudeRoleRuntime
	Mu            *sync.Mutex
	// Changed runs after a bind and after a stop, without the lock.
	Changed func()
	// Monitor starts the crash watch of a bound job. It must not block.
	Monitor func(ref string, pid int, token string)
}

// startInput is the job's Claude start: the launch options of spec, under
// the job's name, with the job's skills.
func (j claudeRoleJob) startInput(spec roleSpec) claudeStartInput {
	in := spec.claudeStartInput()
	in.Name, in.Skills = j.Name, j.Skills
	return in
}

func (j claudeRoleJob) changed() {
	if j.Changed != nil {
		j.Changed()
	}
}

// isJob says whether ref is the job bound as the role's session.
func (j claudeRoleJob) isJob(ref string) bool {
	if ref == "" {
		return false
	}
	j.Mu.Lock()
	defer j.Mu.Unlock()
	return ref == j.State.ref
}

// releaseLocked forgets the role's job without ending it. The caller holds
// j.Mu.
func (j claudeRoleJob) releaseLocked() {
	c := j.State
	c.root.Store(nil)
	c.ref, c.model, c.token = "", "", ""
	c.setSession("")
}

func (j claudeRoleJob) setRestarted(v bool) {
	j.Mu.Lock()
	j.State.restarted = v
	j.Mu.Unlock()
}

// startRoleClaude starts, or keeps, the Claude job of a role, resuming
// conversation resume with model. first is a first prompt: a start with one
// always launches, since an adopted job would never get it, and the prompt
// is not the owner's words. When Claude Code refuses to resume the
// conversation, the engine starts a new one and records the restart.
//
// Only inspecting and publishing the runtime record takes j.Mu. Launching
// Claude, capability checks and waiting for its session file run without it.
func (d *Daemon) startRoleClaude(ctx context.Context, j claudeRoleJob, resume, model, first string) error {
	j.setRestarted(false)
	start := func(resume string) error {
		err := d.startRoleClaudeOnce(ctx, j, resume, model, first)
		var failure *claudeJobFailure
		if errors.As(err, &failure) && failure.ended {
			d.Logf("%s.crash harness=claude reason=startup_job_failed detail=%q", j.LogPrefix, failure.detail)
		}
		return err
	}
	err := start(resume)
	var failure *claudeJobFailure
	if resume == "" || !errors.As(err, &failure) || !failure.recoverable {
		return err
	}
	if err = start(""); err != nil {
		return err
	}
	j.setRestarted(true)
	if d.log != nil && j.RestartNotice != "" {
		d.log.Print(j.RestartNotice)
	}
	return nil
}

func (d *Daemon) startRoleClaudeOnce(ctx context.Context, j claudeRoleJob, resume, model, first string) error {
	c := j.State
	var startGen uint64
	var canAdopt bool
	for {
		j.Mu.Lock()
		ref := c.ref
		root := c.root.Load()
		cToken, cSession, cModel := c.token, c.sessionID(), c.model
		startGen = c.gen
		j.Mu.Unlock()
		canAdopt = ref == "" && first == ""
		if ref == "" {
			break
		}
		sf, ok := findRoleClaudeBg(d.cfg.ClaudeSessionsDir, j.Dir, j.Name, ref)
		tok, alive := "", false
		if root != nil {
			tok, alive = procToken(root.pid)
		}
		status, _ := claudeBgJobState(d.cfg.ClaudeSessionsDir, ref)
		keep := first == "" && ok && !claudeJobEnded(status) && root != nil && alive && tok == cToken && sf.PID == root.pid && cSession == resume && cModel == model

		j.Mu.Lock()
		if c.ref != ref || c.root.Load() != root || c.token != cToken || c.sessionID() != cSession || c.model != cModel {
			j.Mu.Unlock()
			continue
		}
		if keep {
			j.Mu.Unlock()
			return nil
		}
		reason := "configuration_change"
		if !alive || root == nil || tok != cToken || claudeJobEnded(status) {
			reason = claudeCTOEndReason(status)
		}
		stop := d.detachRoleClaudeLocked(j, reason)
		startGen = c.gen
		j.Mu.Unlock()
		// The old job ends before the new one launches, so both never run.
		stop.run()
		break
	}
	// A daemon restart loses the in-memory job ref, but the private background
	// session may still be alive. Bind it before launching another copy.
	if sf, ok := findRoleClaudeBg(d.cfg.ClaudeSessionsDir, j.Dir, j.Name, ""); canAdopt && ok && func() bool {
		status, _ := claudeBgJobState(d.cfg.ClaudeSessionsDir, sf.JobID)
		return !claudeJobEnded(status)
	}() && d.bindRoleClaude(j, sf, model, resume, "adopted", startGen) {
		return nil
	}
	sf, err := d.launchLocalRoleClaude(withLocalRoleLaunch(ctx), j, resume, model, first)
	if err != nil {
		return err
	}
	if !d.bindRoleClaude(j, sf, model, resume, "started", startGen) {
		return fmt.Errorf("%s session did not start: its process is gone", j.Label)
	}
	return nil
}

// bindRoleClaude records sf as the role's job when the record is still at
// generation gen. A job that a stop is ending is never bound. A started job
// that lost the race to a stop is ended, so it does not run unbound.
func (d *Daemon) bindRoleClaude(j claudeRoleJob, sf claudeSessionFile, model, resume, mode string, gen uint64) bool {
	token, alive := procToken(sf.PID)
	if !alive {
		return false
	}
	c := j.State
	j.Mu.Lock()
	if c.stopping[sf.JobID] {
		// A stop outside the lock is ending this job and its process.
		j.Mu.Unlock()
		return false
	}
	if c.gen != gen {
		j.Mu.Unlock()
		(claudeLauncher{}).stopID(d, sf.JobID)
		_ = syscall.Kill(sf.PID, syscall.SIGKILL)
		return false
	}
	if mode == "adopted" && c.root.Load() != nil {
		j.Mu.Unlock()
		return true
	}
	c.ref, c.model, c.token = sf.JobID, model, token
	c.setSession(sf.SessionID)
	c.root.Store(&claudeRoleRoot{pid: sf.PID, token: token})
	j.Mu.Unlock()
	d.Logf("%s.start harness=claude mode=%s", j.LogPrefix, mode)
	j.changed()
	if j.Monitor != nil {
		j.Monitor(sf.JobID, sf.PID, token)
	}
	if resume != "" && resume != sf.SessionID && d.log != nil {
		d.log.Printf("%s resumed as a copy: %s -> %s", j.Label, resume, sf.SessionID)
	}
	return true
}

// adoptRoleClaude binds a live job of the role that a daemon restart left
// running, before any MCP child of it asks to connect. model is read only when
// there is a job to bind.
func (d *Daemon) adoptRoleClaude(j claudeRoleJob, model func() (string, bool)) bool {
	if j.State.starting.Load() {
		return false
	}
	j.Mu.Lock()
	bound := j.State.root.Load() != nil
	gen := j.State.gen
	j.Mu.Unlock()
	if bound {
		return false
	}
	sf, ok := findRoleClaudeBg(d.cfg.ClaudeSessionsDir, j.Dir, j.Name, "")
	if !ok {
		return false
	}
	status, _ := claudeBgJobState(d.cfg.ClaudeSessionsDir, sf.JobID)
	if claudeJobEnded(status) {
		return false
	}
	m, ok := model()
	if !ok {
		return false
	}
	return d.bindRoleClaude(j, sf, m, "", "adopted", gen)
}

// detachRoleClaudeLocked forgets the role's job under j.Mu and returns the
// rest of its stop: `claude stop` and the kill, which call other processes and
// run after j.Mu is released (B12). The generation changes at once, so a start
// or a write back that began before the stop drops its result.
func (d *Daemon) detachRoleClaudeLocked(j claudeRoleJob, reason string) ctoStop {
	c := j.State
	c.gen++
	root := c.root.Load()
	ref := c.ref
	j.releaseLocked()
	if ref == "" && root == nil {
		return nil
	}
	if ref != "" {
		if c.stopping == nil {
			c.stopping = map[string]bool{}
		}
		c.stopping[ref] = true
	}
	return ctoStop{func() {
		if ref != "" && reason == "crash" {
			state, detail := claudeBgJobState(d.cfg.ClaudeSessionsDir, ref)
			d.Logf("%s.crash harness=claude reason=job_ended state=%q detail=%q", j.LogPrefix, claudeCTOErrorOutput([]byte(state)), detail)
		}
		(claudeLauncher{}).stopID(d, ref)
		if root != nil {
			token, alive := procToken(root.pid)
			if alive && token == root.token {
				pgid, err := syscall.Getpgid(root.pid)
				if err == nil && pgid == root.pid {
					_ = syscall.Kill(-root.pid, syscall.SIGKILL)
				} else {
					_ = syscall.Kill(root.pid, syscall.SIGKILL)
				}
			}
		}
		if ref == "" {
			return
		}
		j.Mu.Lock()
		delete(c.stopping, ref)
		j.Mu.Unlock()
		d.Logf("%s.stop harness=claude reason=%s", j.LogPrefix, reason)
		j.changed()
	}}
}

// stopRoleClaude stops the role's job. The caller does not hold j.Mu.
func (d *Daemon) stopRoleClaude(j claudeRoleJob, reason string) {
	j.Mu.Lock()
	stop := d.detachRoleClaudeLocked(j, reason)
	j.Mu.Unlock()
	stop.run()
}

func sameRoleDir(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if real, err := filepath.EvalSymlinks(a); err == nil {
		a = real
	}
	if real, err := filepath.EvalSymlinks(b); err == nil {
		b = real
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// findRoleClaudeBg finds only a live background job named name that runs in
// the role's private folder dir. The PID file name must match the session's
// PID. An empty ref allows adoption of any matching live job after a daemon
// restart.
func findRoleClaudeBg(sessions, dir, name, ref string) (claudeSessionFile, bool) {
	entries, err := os.ReadDir(sessions)
	if err != nil {
		return claudeSessionFile{}, false
	}
	for _, entry := range entries {
		raw, err := os.ReadFile(filepath.Join(sessions, entry.Name()))
		if err != nil {
			continue
		}
		var sf struct {
			claudeSessionFile
			Cwd  string `json:"cwd"`
			Name string `json:"name"`
		}
		if json.Unmarshal(raw, &sf) != nil || sf.PID <= 1 || entry.Name() != strconv.Itoa(sf.PID)+".json" || sf.SessionID == "" || sf.Kind != "bg" || (sf.JobID == "" || (ref != "" && sf.JobID != ref)) || sf.Name != name || !sameRoleDir(sf.Cwd, dir) {
			continue
		}
		if _, alive := procToken(sf.PID); alive {
			return sf.claudeSessionFile, true
		}
	}
	return claudeSessionFile{}, false
}

// claudeBgJobState reads a background job's state and detail. Terminal
// failure states are authoritative: a session file can appear before a resume
// fails. Claude Code writes {"state": ..., "detail": ...}; older builds used
// status and error, so both are read.
func claudeBgJobState(sessions, ref string) (string, string) {
	if filepath.Base(ref) != ref {
		return "", ""
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(sessions), "jobs", ref, "state.json"))
	if err != nil {
		return "", ""
	}
	var state struct {
		State  string          `json:"state"`
		Detail json.RawMessage `json:"detail"`
		Status string          `json:"status"`
		Error  json.RawMessage `json:"error"`
	}
	if json.Unmarshal(raw, &state) != nil {
		return "", ""
	}
	status := state.State
	if status == "" {
		status = state.Status
	}
	detail := strings.Trim(string(state.Detail), `"`)
	if detail == "" || detail == "null" {
		detail = strings.Trim(string(state.Error), `"`)
	}
	if detail == "" || detail == "null" {
		detail = status
	}
	return strings.ToLower(status), claudeCTOErrorOutput([]byte(detail))
}

// claudeJobEnded reports a job state that means the background job is gone.
// A live job can be done between turns. For that and unknown states, the
// process check decides whether it is still alive.
func claudeJobEnded(state string) bool {
	switch state {
	case "failed", "crashed", "killed", "stopped":
		return true
	}
	return false
}
