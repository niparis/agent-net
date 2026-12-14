package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

// Keep the background thread subscribed. The discovery client remains
// read-only, and no turn starts here.
// Ordinary sessions keep the owner's policy; unattended roles use theirs.
func (d *Daemon) prepareOwnerCodex(ctx context.Context, r protocol.StartedSession) (protocol.StartedSession, error) {
	return d.prepareOwnerCodexThread(ctx, r, false)
}

// dialOwnerCodex connects to the shared app server. Nothing starts it after a
// reboot, or on a machine where the owner has not run Codex yet, so a missing
// control socket starts the server with Codex's own command, then dials again.
func (d *Daemon) dialOwnerCodex(ctx context.Context) (*codexRPC, error) {
	sock := codexSocketPath(d.cfg.CodexHome)
	rpc, err := dialCodexSocketWithAnswer(ctx, sock, d.helloVersion(), nil, leaveCodexRequestUnanswered)
	if !codexServerDown(err) {
		return rpc, err
	}
	if err := d.startCodexAppServer(ctx); err != nil {
		return nil, fmt.Errorf("cannot start the Codex app server: %w", err)
	}
	return dialCodexSocketWithAnswer(ctx, sock, d.helloVersion(), nil, leaveCodexRequestUnanswered)
}

func (d *Daemon) prepareOwnerCodexThread(ctx context.Context, r protocol.StartedSession, resume bool) (protocol.StartedSession, error) {
	ctx, cancel := context.WithTimeout(ctx, d.workerSettings("").StartTimeout)
	defer cancel()
	rpc, err := d.dialOwnerCodex(ctx)
	if err != nil {
		return r, err
	}
	return d.prepareOwnerCodexOn(ctx, r, resume, rpc)
}

// ownerCodexRPC also permits testing thread lifetime without a listening socket.
type ownerCodexRPC interface {
	ownerCodexSubscription
	call(context.Context, string, any) (json.RawMessage, error)
}

func (d *Daemon) prepareOwnerCodexOn(ctx context.Context, r protocol.StartedSession, resume bool, rpc ownerCodexRPC) (protocol.StartedSession, error) {
	var err error
	retained := false
	defer func() {
		if !retained {
			rpc.close()
		}
	}()
	if r.AgentID != "" {
		if err = d.reserveStartAgent(ctx, "codex", "", r.AgentID, r.ID, r.Path, r.Project); err != nil {
			return r, err
		}
	}
	params := map[string]any{"cwd": r.Path}
	// The app server takes no text per turn. A thread that agent-net starts or
	// resumes gets the charter, with the owner's global rules, as developer
	// instructions, so the rules reach it even when it does not read the MCP
	// server instructions.
	instructions := d.codexStartBlock(ctx, r.ID, r.Project)
	if extra := roleInstructionsBlock(r.InitialPrompt, r.RoleSkills); extra != "" {
		if instructions != "" {
			instructions += "\n\n" + extra
		} else {
			instructions = extra
		}
	}
	if instructions != "" {
		params["developerInstructions"] = instructions
	}
	config := d.codexOwnerRolePolicy(ctx, r, params)
	setCodexModel(params, config, r.Model)
	if len(config) != 0 {
		params["config"] = config
	}
	method := "thread/start"
	if resume {
		method = "thread/resume"
		params["threadId"] = r.NativeID
	}
	raw, err := rpc.call(ctx, method, params)
	// Shared-server stop archives history. Restore it only when Codex says
	// this resume needs it, so an ordinary resume stays a single request.
	if resume && err != nil && strings.Contains(err.Error(), " is archived.") {
		if _, err = rpc.call(ctx, "thread/unarchive", map[string]any{"threadId": r.NativeID}); err != nil {
			return r, fmt.Errorf("Codex could not restore the archived conversation: %w", err)
		}
		raw, err = rpc.call(ctx, method, params)
	}
	if err != nil {
		return r, err
	}
	var out struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if json.Unmarshal(raw, &out) != nil || out.Thread.ID == "" {
		return r, errors.New("Codex answered without a thread ID")
	}
	r.NativeID = out.Thread.ID
	// No skill roots here. The owner's app server is shared by every thread on
	// the machine and skills/extraRoots/set has no thread argument, so one
	// session's call would replace the roots of all the others. These sessions
	// keep the everyone skills from the user folder, as a hand-started one does
	// (decision 0169, task 4). Only a worker's own app server is told.
	if err := d.bindRepoStart(ctx, r); err != nil {
		return r, err
	}
	if r.AgentID != "" {
		if err = d.reserveStartAgent(ctx, "codex", r.NativeID, r.AgentID, r.ID, r.Path, r.Project); err != nil {
			return r, err
		}
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		r.SessionID = d.SessionID("codex", r.NativeID)
		if r.SessionID != "" {
			d.liftOpenCodeStop("codex", r.NativeID)
			d.retainOwnerCodex(r.NativeID, rpc)
			retained = true
			d.noteRequestedModel("codex", r.NativeID, r.Model)
			return r, nil
		}
		select {
		case <-ctx.Done():
			return r, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (d *Daemon) codexOwnerRolePolicy(ctx context.Context, r protocol.StartedSession, params map[string]any) map[string]any {
	config := map[string]any{}
	profile := toolcatalog.Role(r.MCPProfile)
	unattended := r.FullPower || r.Type == "chief" || r.Type == "merger"
	if unattended && !codexFullAccess(params, r.FullPower, profile) {
		params["approvalPolicy"] = "never"
		var roots []string
		if r.Type == "merger" {
			roots = workerGitRoots(ctx, r.Path)
			// The thread runs on the owner's app server, whose environment the
			// daemon does not set, so its tools keep their caches where the OS
			// puts them.
			if cache, err := os.UserCacheDir(); err == nil && os.MkdirAll(cache, 0o700) == nil {
				roots = append(roots, cache)
			}
		}
		sandbox := writeSandbox(roots, true)
		params["sandbox"] = sandbox.mode
		maps.Copy(config, sandbox.config)
	}
	if profile == toolcatalog.RoleCTO {
		config["mcp_servers"] = map[string]any{
			ctoCodexMCP: d.ctoProfileCodexMCP(),
			"agent-net": map[string]any{
				"enabled": false,
			},
		}
	}
	return config
}

// A role's thread on the owner's shared app server and the CTO's thread on its
// private one take their policy, model and MCP server from the helpers below,
// so a role's Codex launch has one source (decision 0203).

// codexFullAccess gives a full-power role of the cto profile no approval
// prompts and full access (decision 0157), and says whether it did.
func codexFullAccess(params map[string]any, fullPower bool, profile toolcatalog.Role) bool {
	if !fullPower || profile != toolcatalog.RoleCTO {
		return false
	}
	params["approvalPolicy"], params["sandbox"] = "never", "danger-full-access"
	return true
}

// setCodexModel puts a model in a thread's fields: its name, and its reasoning
// effort (a ":high" suffix) in the thread config.
func setCodexModel(params, config map[string]any, model string) {
	name, effort := splitCodexModel(model)
	if name != "" {
		params["model"] = name
	}
	if effort != "" {
		config["model_reasoning_effort"] = effort
	}
}

// codexRoleThreadParams is the thread/start and thread/resume fields of a role
// on its own app server, from its roleSpec. That app server carries the role's
// MCP server, so the thread does not.
func codexRoleThreadParams(spec roleSpec, cwd, model string) map[string]any {
	params := map[string]any{"cwd": cwd}
	if block := roleInstructionsBlock(spec.InitialPrompt, spec.Skills); block != "" {
		params["developerInstructions"] = block
	}
	codexFullAccess(params, spec.FullPower, spec.MCPProfile)
	config := map[string]any{}
	setCodexModel(params, config, model)
	if len(config) != 0 {
		params["config"] = config
	}
	return params
}

// ctoProfileCodexMCP is the MCP server of the cto profile in Codex: the cto
// role server, with its tools allowed without asking.
func (d *Daemon) ctoProfileCodexMCP() map[string]any {
	return map[string]any{
		"command":                     d.cfg.Exe,
		"args":                        []string{"cto-mcp"},
		"env":                         map[string]string{"AGENT_NET_SOCKET": d.cfg.SocketPath, "AGENT_NET_CTO": "1"},
		"default_tools_approval_mode": "approve",
	}
}

// codexServerArgs is an MCP server as -c flags of an app server. The values
// are TOML: JSON strings and lists are valid TOML, and env is an inline table
// whose keys are variable names, so bare keys.
func codexServerArgs(name string, server map[string]any) []string {
	q := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	var args []string
	for _, key := range slices.Sorted(maps.Keys(server)) {
		value := q(server[key])
		if env, ok := server[key].(map[string]string); ok {
			pairs := make([]string, 0, len(env))
			for _, k := range slices.Sorted(maps.Keys(env)) {
				pairs = append(pairs, k+"="+q(env[k]))
			}
			value = "{" + strings.Join(pairs, ",") + "}"
		}
		args = append(args, "-c", "mcp_servers."+name+"."+key+"="+value)
	}
	return args
}

// codexThreadInstructions is the charter text for a Codex thread of a project.
func (d *Daemon) codexThreadInstructions(ctx context.Context, project string) string {
	return d.orGlobalCharter(ctx, d.charterContext(ctx, project))
}

// launchOwnerCodex starts an owner Codex session on the shared app server and
// registers it. Nothing here needs a terminal: the thread lives in the app
// server, and a viewer (`codex resume --remote`) is the optional view step.
// The first message goes in through the daemon, from its writer.
func (d *Daemon) launchOwnerCodex(ctx context.Context, r protocol.StartedSession, first startFirstMessage, view startView, notify bool) (protocol.StartedSession, error) {
	bin, err := d.harnessBinary("codex")
	if err != nil {
		return r, err
	}
	r, err = d.prepareOwnerCodex(ctx, r)
	if err != nil {
		return r, err
	}
	if err := d.startRegistered(ctx, &r); err != nil {
		return r, err
	}
	if err := d.sendFirstMessage(ctx, r.SessionID, first); err != nil {
		keepUnsentFirstMessage(&r, first)
		return r, err
	}
	r.Status = "started"
	d.showStart(&r, d.codexViewPlan(bin, r), view)
	if notify {
		d.notifySessionStart(r)
	}
	return r, nil
}

// codexViewPlan is the command that shows a thread of the shared app server.
func (d *Daemon) codexViewPlan(bin string, r protocol.StartedSession) protocol.EnterPlan {
	plan := protocol.EnterPlan{Argv: []string{bin, "resume", "--remote", "unix://", r.NativeID}, Dir: r.Path, Host: r.Hostname, Note: "Press ctrl+] to come back here; Codex keeps running."}
	if home, def := d.cfg.CodexHome, defaultCodexHome(); home != "" && home != def {
		plan.Env = map[string]string{"CODEX_HOME": home}
	}
	return plan
}

func (d *Daemon) resumeOwnerCodex(ctx context.Context, r protocol.StartedSession, socket, pane string) (protocol.StartedSession, error) {
	bin, err := d.harnessBinary("codex")
	if err != nil {
		return r, err
	}
	r, err = d.prepareOwnerCodexThread(ctx, r, true)
	if err != nil {
		return r, err
	}
	// A Codex thread the app server could not find is a new conversation: the
	// old session's work moves to it.
	d.adoptResumedSession(ctx, r.Resumes, r.SessionID)
	opened := d.viewPlan(r.SessionID, r.Project, false, d.codexViewPlan(bin, r))
	r.EnterPlan = &opened
	r.Status = "started"
	return r, nil
}

// launchLocalRoleCodex starts the private app server of a role and connects
// to it. Only the local daemon's role engine may call it: the server carries
// the role's MCP profile, full power, skills and prompt, which
// validateRoleStartOptions keeps from every other caller. The server is
// published under the role's lock as soon as it runs, so its PID roots the
// role's process tree before any MCP child of it asks to connect. The role's
// start lock is held.
func (d *Daemon) launchLocalRoleCodex(ctx context.Context, s codexRoleServer) (*codexRPC, error) {
	if !isLocalRoleLaunch(ctx) {
		return nil, fmt.Errorf("%s is reserved for local daemon role launches", s.Label)
	}
	c := s.State
	bin, err := d.harnessBinary("codex")
	if err != nil {
		return nil, err
	}
	spec := s.Spec(ctx)
	if err := validateRoleServerOptions(ctx, spec); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return nil, err
	}
	token := protocol.NewToken()
	tokenPath := filepath.Join(s.Dir, "token")
	if err := os.WriteFile(tokenPath, []byte(token), 0o600); err != nil {
		return nil, err
	}
	logf, err := os.OpenFile(filepath.Join(s.Dir, "codex.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	defer logf.Close()
	env := roleProcessEnv(spec.MCPProfile, map[string]string{"AGENT_NET_SOCKET": d.cfg.SocketPath, "AGENT_NET_WORKER": "", "AGENT_NET_WORKER_SESSION_FILE": ""})
	if d.cfg.CodexHome != "" {
		env["CODEX_HOME"] = d.cfg.CodexHome
	}
	for attempt := 0; attempt < 3; attempt++ {
		port, err := d.workerFreePort()
		if err != nil {
			return nil, err
		}
		addr := "127.0.0.1:" + strconv.Itoa(port)
		cmd := exec.Command(bin, d.codexRoleArgs(spec, addr, tokenPath)...)
		cmd.Dir = s.Dir
		cmd.Env = workerEnv(os.Environ(), env)
		cmd.Stdout, cmd.Stderr = logf, logf
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("start %s: %w", s.Label, err)
		}
		run := &ctoProcess{}
		exited := make(chan struct{})
		s.Mu.Lock()
		c.cmd, c.exited, c.run, c.addr, c.token = cmd, exited, run, addr, token
		c.pid.Store(int64(cmd.Process.Pid))
		s.Mu.Unlock()
		go d.waitRoleCodex(s, cmd, run, exited)
		up := func() bool {
			select {
			case <-exited:
				return false
			default:
				return true
			}
		}
		rpc, err := dialCodexWS(ctx, addr, token, d.helloVersion(), up, s.Note, s.Answer)
		s.Mu.Lock()
		if err == nil && c.cmd == cmd {
			c.rpc = rpc
			run.started.Store(true)
			s.Mu.Unlock()
			d.Logf("%s.start harness=codex", s.LogPrefix)
			s.changed()
			return rpc, nil
		}
		if err == nil {
			// A stop came while the server was dialled.
			s.Mu.Unlock()
			rpc.close()
			return nil, fmt.Errorf("%s server was stopped while it started", s.Label)
		}
		var stop ctoStop
		if c.cmd == cmd {
			stop = d.detachRoleCodexLocked(s, "start_failed")
		}
		s.Mu.Unlock()
		stop.run()
		if !errors.Is(err, errCodexExited) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("%s: %w", s.Label, errCodexExited)
}

func leaveCodexRequestUnanswered(string, json.RawMessage) any { return codexNoReply{} }
