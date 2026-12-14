package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

// Keep the background thread subscribed. The discovery client remains
// read-only, and no turn starts here.
// Full sessions run with full access and no approval prompts.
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
	sid := firstNonEmpty(r.Resumes, d.SessionID("codex", r.NativeID))
	instructions := d.codexStartBlock(ctx, sid, r.Project, r.AgentID)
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
	codexFullAccess(params)
	if profile == toolcatalog.RoleCTO {
		servers := map[string]any{ctoCodexMCP: d.ctoProfileCodexMCP()}
		// The owner's own agent-net server is off, so the CTO has only its role
		// identity. Codex refuses the switch for a server it does not define.
		if codexConfigDefinesAgentNet(codexHome(d.cfg)) {
			servers["agent-net"] = map[string]any{"enabled": false}
		}
		config["mcp_servers"] = servers
	}
	return config
}

// The threads of a role and of the CTO on the shared app server take their
// policy, model and MCP server from the helpers below, so a role's Codex launch
// has one source (decision 0203).

// codexFullAccess sets the policy of every full session, independent of the
// machine config. Workers use codexSandbox.threadParams instead.
func codexFullAccess(params map[string]any) {
	params["approvalPolicy"], params["sandbox"] = "never", "danger-full-access"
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

// ctoProfileCodexMCP is the MCP server of the cto profile in Codex: the cto
// role server, with its tools allowed without asking.
func (d *Daemon) ctoProfileCodexMCP() map[string]any {
	return map[string]any{
		"command":                     d.cfg.Exe,
		"args":                        []string{"cto-mcp", "--codex"},
		"env":                         map[string]string{"AGENT_NET_SOCKET": d.cfg.SocketPath, "AGENT_NET_CTO": "1"},
		"default_tools_approval_mode": "approve",
	}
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

// The viewer may resume an unloaded thread, so it must carry the full-session
// policy too. Worker viewers use their private server's sandbox instead.
func codexFullSessionViewArgs(bin, thread string) []string {
	return []string{bin, "resume", "--remote", "unix://", "--dangerously-bypass-approvals-and-sandbox", thread}
}

// codexViewPlan is the command that shows a thread of the shared app server.
func (d *Daemon) codexViewPlan(bin string, r protocol.StartedSession) protocol.EnterPlan {
	plan := protocol.EnterPlan{Argv: codexFullSessionViewArgs(bin, r.NativeID), Dir: r.Path, Host: r.Hostname, Note: "Press ctrl+] to come back here; Codex keeps running."}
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

func leaveCodexRequestUnanswered(string, json.RawMessage) any { return codexNoReply{} }
