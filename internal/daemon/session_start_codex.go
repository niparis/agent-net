package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

// Create the thread, then relinquish the temporary subscription. The
// long-lived discovery client remains read-only, and no turn starts here.
// Ordinary sessions keep the owner's policy; unattended roles use theirs.
func (d *Daemon) prepareOwnerCodex(ctx context.Context, r protocol.StartedSession) (protocol.StartedSession, error) {
	return d.prepareOwnerCodexThread(ctx, r, false)
}

// dialOwnerCodex connects to the shared app server. Nothing starts it after a
// reboot, or on a machine where the owner has not run Codex yet, so a missing
// control socket starts the server with Codex's own command, then dials again.
func (d *Daemon) dialOwnerCodex(ctx context.Context) (*codexRPC, error) {
	sock := codexSocketPath(d.cfg.CodexHome)
	rpc, err := dialCodexSocket(ctx, sock, d.helloVersion(), nil)
	if !codexServerDown(err) {
		return rpc, err
	}
	if err := d.startCodexAppServer(ctx); err != nil {
		return nil, fmt.Errorf("cannot start the Codex app server: %w", err)
	}
	return dialCodexSocket(ctx, sock, d.helloVersion(), nil)
}

func (d *Daemon) prepareOwnerCodexThread(ctx context.Context, r protocol.StartedSession, resume bool) (protocol.StartedSession, error) {
	ctx, cancel := context.WithTimeout(ctx, d.workerSettings("").StartTimeout)
	defer cancel()
	rpc, err := d.dialOwnerCodex(ctx)
	if err != nil {
		return r, err
	}
	defer rpc.close()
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
	if r.Model != "" {
		model, effort := splitCodexModel(r.Model)
		params["model"] = model
		if effort != "" {
			config["model_reasoning_effort"] = effort
		}
	}
	if len(config) != 0 {
		params["config"] = config
	}
	method := "thread/start"
	if resume {
		method = "thread/resume"
		params["threadId"] = r.NativeID
	}
	raw, err := rpc.call(ctx, method, params)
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
			d.noteRequestedModel("codex", r.NativeID, r.Model)
			return r, d.checkStartAgent(ctx, r)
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
	unattended := r.FullPower || r.Type == "chief" || r.Type == "merger"
	if unattended {
		params["approvalPolicy"] = "never"
		if r.FullPower && r.MCPProfile == string(toolcatalog.RoleCTO) {
			params["sandbox"] = "danger-full-access"
		} else {
			var roots []string
			if r.Type == "merger" {
				roots = append(workerGitRoots(ctx, r.Path), d.workerGoCacheDir(), d.workerSandboxGoTmpDir())
				config["shell_environment_policy"] = map[string]any{"set": map[string]string{"GOCACHE": d.workerGoCacheDir()}}
			}
			sandbox := writeSandbox(roots, true)
			params["sandbox"] = sandbox.mode
			for k, v := range sandbox.config {
				config[k] = v
			}
		}
	}
	if r.MCPProfile == string(toolcatalog.RoleCTO) {
		config["mcp_servers"] = map[string]any{
			ctoCodexMCP: map[string]any{
				"command":                     d.cfg.Exe,
				"args":                        []string{"cto-mcp"},
				"env":                         map[string]string{"AGENT_NET_SOCKET": d.cfg.SocketPath, "AGENT_NET_CTO": "1"},
				"default_tools_approval_mode": "approve",
			},
			"agent-net": map[string]any{
				"enabled": false,
			},
		}
	}
	return config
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
