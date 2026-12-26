package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

type codexSessionHarness struct{}

func (codexSessionHarness) start(ctx context.Context, d *Daemon, in sessionStartInput) (protocol.StartedSession, error) {
	return d.launchOwnerCodex(ctx, in.r, in.first, startView{socket: in.p.HerdrSocket, pane: in.p.HerdrPaneID, relayed: in.relayed, background: in.p.CTOProposal}, in.notify)
}

func (codexSessionHarness) resume(ctx context.Context, d *Daemon, in sessionResumeInput) (protocol.StartedSession, error) {
	in.r.Type = resumedRole(in.a)
	return d.resumeOwnerCodex(ctx, in.r, in.socket, in.pane)
}

func (codexSessionHarness) wake(ctx context.Context, d *Daemon, a protocol.AgentView, _ string, autonomy bool) error {
	return d.runAutonomyWake(ctx, a, autonomy, d.wakeCodex)
}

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
	return d.prepareOwnerCodexOnWithRefresh(ctx, r, resume, false, rpc)
}

func (d *Daemon) prepareOwnerCodexOnWithRefresh(ctx context.Context, r protocol.StartedSession, resume, refresh bool, rpc ownerCodexRPC) (protocol.StartedSession, error) {
	var err error
	retained := false
	defer func() {
		if !retained {
			rpc.close()
		}
	}()
	if err = d.reservePendingStartAgent(ctx, r); err != nil {
		return r, err
	}
	answered := d.codexStarts.open(r.ID)
	defer answered("")
	params := map[string]any{"cwd": r.Path}
	// Developer instructions outrank every later user turn and stay fixed for
	// the life of the thread, so they hold no charter: a charter edit would
	// never win over the old text. The charter reaches the thread with its
	// next delivered turn (codexAdapter.Deliver), as it does for every harness.
	instructions := roleInstructionsBlock(r.InitialPrompt, r.RoleSkills)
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
		maps.Copy(params, codexResumeParams(r.NativeID))
		sid := firstNonEmpty(r.Resumes, d.SessionID("codex", r.NativeID))
		d.Logf("codex.resume session=%s thread=%s", sid, r.NativeID)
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
	if refresh && out.Thread.ID != r.NativeID {
		return r, errors.New("Codex resumed a different thread")
	}
	answered(out.Thread.ID)
	if refresh && instructions != "" {
		// Resume on an already loaded thread ignores instruction overrides.
		// Append the fresh block to the conversation without ending its viewer.
		items := []any{map[string]any{"type": "message", "role": "developer", "content": []any{map[string]any{"type": "input_text", "text": instructions}}}}
		if _, err := rpc.call(ctx, "thread/inject_items", map[string]any{"threadId": r.NativeID, "items": items}); err != nil {
			return r, fmt.Errorf("Codex could not refresh instructions: %w", err)
		}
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
	if resume {
		d.liftOpenCodeStop("codex", r.NativeID)
	}
	d.codexLaunched(raw, r.NativeID, r.Path)
	if r.SessionID, err = d.awaitSessionID(ctx, "codex", r.NativeID); err != nil {
		return r, err
	}
	if !resume {
		d.liftOpenCodeStop("codex", r.NativeID)
	}
	d.retainOwnerCodex(r.NativeID, rpc)
	retained = true
	d.noteRequestedModel("codex", r.NativeID, r.Model)
	if resume {
		if ls := d.sessionByID(r.SessionID); ls != nil {
			d.pushSession(ls)
		}
	}
	d.rememberSessionProcess(r)
	return r, nil
}

func (d *Daemon) codexOwnerRolePolicy(ctx context.Context, r protocol.StartedSession, params map[string]any) map[string]any {
	config := map[string]any{}
	if r.ID != "" {
		// Codex recursively merges config tables, preserving the owner's other
		// set keys and policy fields while overriding only our launch marker.
		config["shell_environment_policy"] = map[string]any{"set": map[string]string{"AGENT_NET_SESSION": r.ID}}
	}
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
	} else if servers := d.codexLaunchEnv(r.ID); servers != nil {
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
	plan := protocol.EnterPlan{SharedCodexView: true, Argv: codexFullSessionViewArgs(bin, r.NativeID), Dir: r.Path, Host: r.Hostname, Note: "Press ctrl+] to come back here; Codex keeps running."}
	if home, def := d.cfg.CodexHome, defaultCodexHome(); home != "" && home != def {
		plan.Env = map[string]string{"CODEX_HOME": home}
	}
	return plan
}

func (d *Daemon) resumeOwnerCodex(ctx context.Context, r protocol.StartedSession, socket, pane string) (protocol.StartedSession, error) {
	return d.resumeOwnerCodexWithRefresh(ctx, r, socket, pane, false)
}

func (d *Daemon) resumeOwnerCodexWithRefresh(ctx context.Context, r protocol.StartedSession, socket, pane string, refresh bool) (protocol.StartedSession, error) {
	bin, err := d.harnessBinary("codex")
	if err != nil {
		return r, err
	}
	if refresh {
		ctx, cancel := context.WithTimeout(ctx, d.workerSettings("").StartTimeout)
		defer cancel()
		rpc, dialErr := d.dialOwnerCodex(ctx)
		if dialErr != nil {
			return r, dialErr
		}
		r, err = d.prepareOwnerCodexOnWithRefresh(ctx, r, true, true, rpc)
	} else {
		r, err = d.prepareOwnerCodexThread(ctx, r, true)
	}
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

// wakeCodex reopens the saved thread on the shared app server with
// thread/resume, in the session's folder. Codex then lists it as loaded, the
// daemon registers it, and the gateway delivers the queued messages with
// thread/queue/add. No turn starts here and no window opens.
func (d *Daemon) wakeCodex(ctx context.Context, a protocol.AgentView) error {
	r := protocol.StartedSession{Resumes: a.SessionID, ID: protocol.NewID("wake"), Status: "starting", NodeID: d.cfg.NodeID, Hostname: d.hostName(), Harness: "codex", Path: a.Cwd, NativeID: a.NativeID, Type: resumedRole(a), Model: resumedModel(a, "")}
	r, err := d.prepareOwnerCodexThread(ctx, r, true)
	if err != nil {
		return fmt.Errorf("cannot resume the Codex thread: %w", err)
	}
	if r.NativeID != a.NativeID {
		return errors.New("Codex resumed a different thread")
	}
	return nil
}

// codexServerDown reports a failed dial of the control socket because the
// socket is missing or has no listener.
func codexServerDown(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)
}

// startCodexAppServer starts the shared Codex app server with Codex's own
// command, `codex app-server daemon start`, which does nothing when the daemon
// already runs, and then waits for its control socket. It runs in the owner's
// Codex home and changes no Codex file or setting by itself. The command
// output goes to a file, not a pipe, because the daemon it starts outlives it.
func (d *Daemon) startCodexAppServer(ctx context.Context) error {
	bin, err := d.harnessBinary("codex")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, d.workerSettings("").StartTimeout)
	defer cancel()
	out, err := os.CreateTemp("", "agent-net-codex-start-*")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	defer out.Close()
	cmd := exec.CommandContext(ctx, bin, "app-server", "daemon", "start")
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = 5 * time.Second
	env := map[string]string{"PATH": d.sessionSearchPATH()}
	if home, def := d.cfg.CodexHome, defaultCodexHome(); home != "" && home != def {
		env["CODEX_HOME"] = home
	}
	cmd.Env = workerEnv(os.Environ(), env)
	if err := cmd.Run(); err != nil {
		text, _ := os.ReadFile(out.Name())
		if reason := cleanFailure(string(text)); len(text) > 0 {
			return fmt.Errorf("%s: %w", reason, err)
		}
		return err
	}
	sock := codexSocketPath(d.cfg.CodexHome)
	for {
		if target, err := filepath.EvalSymlinks(sock); err == nil {
			if fi, err := os.Lstat(target); err == nil && fi.Mode()&os.ModeSocket != 0 {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the Codex app server started but its control socket %s did not appear", sock)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (codexSessionHarness) stop(ctx context.Context, d *Daemon, in sessionStopInput) (protocol.SessionStopResult, error) {
	ls, info, name, result := in.ls, in.info, in.name, in.result
	// A refresh can drop a thread's row while its session is still known.
	// Discovery also recorded where the thread runs, so that record decides
	// too, and a shared thread never falls to the terminal lookup.
	if a, ok := d.adapters["codex"].(*codexAdapter); ok && (a.isThread(info.NativeID) || info.Delivery == codexAppServerDelivery) {
		d.Logf("codex.stop session=%s thread=%s", in.id, info.NativeID)
		d.markOwnerStop(ls, true)
		if err := a.archive(ctx, info.NativeID); err != nil {
			d.markOwnerStop(ls, false)
			return protocol.SessionStopResult{}, fmt.Errorf("Codex could not stop %s: %w", name, err)
		}
		d.releaseOwnerCodex(info.NativeID)
		result.Note = "Stopped " + name + ". The conversation is archived in Codex."
		return result, nil
	}
	if info.Mode != protocol.ModeForeground && info.Status != "busy" && d.releaseOwnerCodex(info.NativeID) {
		d.markOwnerStop(ls, true)
		return result, nil
	}
	res, err := d.stopTerminalResult(ctx, in)
	if err == nil {
		d.releaseOwnerCodex(info.NativeID)
	}
	return res, err
}
