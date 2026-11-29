package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

// A role can keep its Codex or OpenCode session in a private server that the
// daemon owns, apart from the owner's shared Codex app server and shared
// OpenCode service (decision 0203, part 2C.7). The CTO is that role: its
// server is a root of the process tree cto-mcp admits (isCTOPeer), so the
// daemon must know its PID, and its MCP server, agent, prompt and permissions
// are server configuration the owner's shared service must not carry.
//
// The engine below starts, keeps, reaps after a crash, detaches and stops such
// a server for any codexRoleServer or openCodeRoleServer, with no branch on
// the role's name. The launches themselves are launchLocalRoleCodex in
// session_start_codex.go and launchLocalRoleOpenCode in
// session_start_opencode.go.

// roleProcessEnv is the environment a role's private server and its children
// get from the role's MCP profile. AGENT_NET_CTO marks the CTO's tree; any
// other role clears it, so a server never inherits the mark.
func roleProcessEnv(profile toolcatalog.Role, env map[string]string) map[string]string {
	if profile == toolcatalog.RoleCTO {
		env["AGENT_NET_CTO"] = "1"
	} else {
		env["AGENT_NET_CTO"] = ""
	}
	return env
}

// validateRoleServerOptions checks a role's launch options as every session
// start does, so a private server never carries the local-only options for a
// caller that is not the local role engine.
func validateRoleServerOptions(ctx context.Context, spec roleSpec) error {
	return validateRoleStartOptions(ctx, protocol.SessionStartRequest{
		MCPProfile:    string(spec.MCPProfile),
		FullPower:     spec.FullPower,
		RoleSkills:    spec.Skills,
		InitialPrompt: spec.InitialPrompt,
	})
}

// codexRoleRuntime is the runtime record of a role's private Codex app
// server. Its fields are guarded by the lock its codexRoleServer names
// (cto.mu for the CTO), except pid, which the process-tree check reads, and
// the turn state, which the read loop writes under nmu. The lock is held only
// to read and publish them, never across a call to the app server (B12):
// start serializes the start of the server and the load of its thread
// instead, and a caller that is cancelled leaves it.
type codexRoleRuntime struct {
	start  ctoDispatchLock
	pid    atomic.Int64
	cmd    *exec.Cmd
	exited chan struct{}
	run    *ctoProcess
	addr   string
	token  string
	rpc    *codexRPC
	thread string // the thread loaded in this server

	nmu   sync.Mutex
	busy  bool
	taken map[string]bool // queued message ID -> a turn took it
}

// codexRoleThread is where a role keeps its Codex thread. The engine resumes
// the stored thread or starts a new one; the role stores it.
type codexRoleThread struct {
	// Stored is the role's thread, or "" when it has none.
	Stored func() (string, error)
	// Started records a new thread the server started.
	Started func(id string) error
	// Loaded reads the answer of a thread/start or thread/resume, such as
	// the model the server reports.
	Loaded func(ctx context.Context, answer json.RawMessage)
}

// codexRoleServer is a role whose Codex session runs in a private app server.
// Spec builds the launch options, and it may read the gateway, so the engine
// calls it only for a launch or a thread load.
type codexRoleServer struct {
	// Dir is the private folder the server runs in.
	Dir string
	// Label names the server in errors, such as "CTO Codex".
	Label string
	// LogPrefix starts the server's log lines, such as "cto".
	LogPrefix string
	// Skills is the graph node the server takes its skill roots from.
	Skills skillNode
	Spec   func(context.Context) roleSpec
	State  *codexRoleRuntime
	Mu     *sync.Mutex
	Thread codexRoleThread
	// Note reads the notifications of the server. Answer answers its
	// requests.
	Note   func(method string, raw json.RawMessage)
	Answer func(method string, raw json.RawMessage) any
	// Changed runs after a start and after a stop, without the lock.
	Changed func()
}

func (s codexRoleServer) changed() {
	if s.Changed != nil {
		s.Changed()
	}
}

// codexRoleArgs is the app server command line of a role. The MCP server of
// the cto profile is set on the server itself, so every thread and MCP child
// of it runs under this process (the cto-mcp process-tree check), and the
// owner's own agent-net server is turned off, so the role has only its role
// identity.
func (d *Daemon) codexRoleArgs(spec roleSpec, addr, tokenPath string) []string {
	args := []string{"app-server", "--listen", "ws://" + addr, "--ws-auth", "capability-token", "--ws-token-file", tokenPath}
	if spec.MCPProfile == toolcatalog.RoleCTO {
		args = append(args, codexServerArgs(ctoCodexMCP, d.ctoProfileCodexMCP())...)
		if codexConfigDefinesAgentNet(codexHome(d.cfg)) {
			args = append(args, "-c", "mcp_servers.agent-net.enabled=false")
		}
	}
	return args
}

// startRoleCodex starts, or keeps, a role's private app server and returns
// its connection. A server that crashed, never connected or lost its
// connection is detached first. With load, it also loads the role's thread:
// the stored one, resumed, or a new one (fresh).
func (d *Daemon) startRoleCodex(ctx context.Context, s codexRoleServer, model string, load bool) (rpc *codexRPC, thread string, fresh bool, err error) {
	c := s.State
	if err = c.start.lock(ctx); err != nil {
		return nil, "", false, err
	}
	defer c.start.unlock()
	var stop ctoStop
	s.Mu.Lock()
	if c.cmd != nil {
		select {
		case <-c.exited:
			stop = d.detachRoleCodexLocked(s, "crash")
		default:
			if c.rpc == nil {
				stop = d.detachRoleCodexLocked(s, "start_failed")
			} else if c.rpc.isDead() {
				stop = d.detachRoleCodexLocked(s, "connection_lost")
			}
		}
	}
	rpc, thread = c.rpc, c.thread
	s.Mu.Unlock()
	stop.run()
	if rpc == nil {
		if rpc, err = d.launchLocalRoleCodex(withLocalRoleLaunch(ctx), s); err != nil {
			return nil, "", false, err
		}
	}
	if !load || thread != "" {
		return rpc, thread, false, nil
	}
	if thread, fresh, err = d.loadRoleCodexThread(ctx, s, rpc, model); err != nil {
		return nil, "", false, err
	}
	s.Mu.Lock()
	same := c.rpc == rpc
	if same {
		c.thread = thread
	}
	s.Mu.Unlock()
	if !same {
		return nil, "", false, fmt.Errorf("%s server stopped while its thread loaded", s.Label)
	}
	d.setCodexSkillRoots(ctx, rpc, s.Skills)
	return rpc, thread, fresh, nil
}

// loadRoleCodexThread resumes the role's stored thread in the server, or
// starts a new one when there is none or Codex lost it.
func (d *Daemon) loadRoleCodexThread(ctx context.Context, s codexRoleServer, rpc *codexRPC, model string) (thread string, fresh bool, err error) {
	stored, err := s.Thread.Stored()
	if err != nil {
		return "", false, err
	}
	spec := s.Spec(ctx)
	params := codexRoleThreadParams(spec, s.Dir, model)
	if stored != "" {
		params["threadId"] = stored
		raw, err := rpc.call(ctx, "thread/resume", params)
		if err == nil {
			s.loaded(ctx, raw)
			return stored, false, nil
		}
		d.Logf("%s.codex resume of %s failed, a new thread starts: %v", s.LogPrefix, stored, err)
		delete(params, "threadId")
	}
	raw, err := rpc.call(ctx, "thread/start", params)
	if err != nil {
		return "", false, fmt.Errorf("codex refused %s thread: %w", spec.errorLabel(), err)
	}
	var started struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if json.Unmarshal(raw, &started) != nil || started.Thread.ID == "" {
		return "", false, fmt.Errorf("codex answered without a thread ID: %s", truncate(string(raw), 200))
	}
	if err = s.Thread.Started(started.Thread.ID); err != nil {
		return "", false, err
	}
	s.loaded(ctx, raw)
	return started.Thread.ID, true, nil
}

func (s codexRoleServer) loaded(ctx context.Context, raw json.RawMessage) {
	if s.Thread.Loaded != nil {
		s.Thread.Loaded(ctx, raw)
	}
}

// waitRoleCodex reaps a role's app server and logs a crash.
func (d *Daemon) waitRoleCodex(s codexRoleServer, cmd *exec.Cmd, run *ctoProcess, exited chan struct{}) {
	err := cmd.Wait()
	s.State.pid.CompareAndSwap(int64(cmd.Process.Pid), 0)
	if !run.expected.Load() {
		// Reap the MCP servers left in the private process group.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if run.started.Load() {
			d.Logf("%s.crash harness=codex error=%v", s.LogPrefix, err)
		}
	}
	close(exited)
	s.changed()
}

// detachRoleCodexLocked forgets a role's app server under s.Mu and returns
// the kill of it and its MCP servers, the wait for its exit and the close of
// its connection, which run after s.Mu is released (B12). The thread stays on
// disk, so the next start resumes it.
func (d *Daemon) detachRoleCodexLocked(s codexRoleServer, reason string) ctoStop {
	c := s.State
	if c.cmd == nil {
		return nil
	}
	intentional := false
	select {
	case <-c.exited:
	default:
		intentional = true
		c.run.expected.Store(true)
	}
	cmd, exited, run, rpc := c.cmd, c.exited, c.run, c.rpc
	c.pid.Store(0)
	c.cmd, c.exited, c.run, c.rpc = nil, nil, nil, nil
	c.addr, c.token, c.thread = "", "", ""
	c.nmu.Lock()
	c.busy, c.taken = false, nil
	c.nmu.Unlock()
	return ctoStop{func() {
		if intentional {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-exited
		}
		if rpc != nil {
			rpc.close()
		}
		if intentional && run.started.Load() {
			d.Logf("%s.stop harness=codex reason=%s", s.LogPrefix, reason)
		}
		s.changed()
	}}
}

// stopRoleCodex stops a role's app server. The caller does not hold s.Mu.
func (d *Daemon) stopRoleCodex(s codexRoleServer, reason string) {
	s.Mu.Lock()
	stop := d.detachRoleCodexLocked(s, reason)
	s.Mu.Unlock()
	stop.run()
}

// runningLocked says whether the app server is alive. The caller holds the
// server's lock.
func (c *codexRoleRuntime) runningLocked() bool {
	if c.cmd == nil {
		return false
	}
	select {
	case <-c.exited:
		return false
	default:
		return true
	}
}

// openCodeRoleRuntime is the runtime record of a role's private OpenCode
// server. Its fields are guarded by the lock its openCodeRoleServer names
// (cto.mu for the CTO), except pid, which the process-tree check reads. gen
// changes on every detach, so a start that began before a stop drops its
// server.
type openCodeRoleRuntime struct {
	pid               atomic.Int64
	gen               uint64
	cmd               *exec.Cmd
	exited            chan struct{}
	run               *ctoProcess
	base, password    string
	version, identity string
}

// clearServerLocked forgets the server in memory. The caller holds the lock
// and ends the process itself (detachRoleOpenCodeLocked).
func (c *openCodeRoleRuntime) clearServerLocked() {
	c.pid.Store(0)
	c.cmd = nil
	c.exited = nil
	c.run = nil
	c.base = ""
	c.password = ""
	c.version = ""
	c.identity = ""
}

// runningLocked says whether the server is alive. The caller holds the
// server's lock.
func (c *openCodeRoleRuntime) runningLocked() bool {
	if c.cmd == nil {
		return false
	}
	select {
	case <-c.exited:
		return false
	default:
		return true
	}
}

// openCodeRoleServer is a role whose OpenCode session runs in a private
// server. OpenCode reads its agent, system prompt, permissions and MCP server
// when the process starts, so Spec is the role's static spec and its folder
// is the server's folder.
type openCodeRoleServer struct {
	// Label names the server in errors, such as "CTO OpenCode".
	Label string
	// LogPrefix starts the server's log lines and its identity, such as
	// "cto".
	LogPrefix string
	Spec      func() roleSpec
	State     *openCodeRoleRuntime
	Mu        *sync.Mutex
	// Ready checks a server before it is published, such as that its role
	// agent is listed. It may update the version. Nil accepts any server
	// that answered.
	Ready func(ctx context.Context, base, password string, version *string, identity string, info []byte) error
	// Cleared runs under Mu when the server is forgotten, so the role drops
	// what it kept about the server's conversation.
	Cleared func()
	// Started runs after a new server is published, without the lock.
	Started func()
	// Changed runs after a start and after a stop, without the lock.
	Changed func()
}

func (s openCodeRoleServer) changed() {
	if s.Changed != nil {
		s.Changed()
	}
}

// openCodeRoleLaunch is a private OpenCode server that launchLocalRoleOpenCode
// started and the engine has not published yet.
type openCodeRoleLaunch struct {
	cmd               *exec.Cmd
	exited            chan struct{}
	run               *ctoProcess
	base, password    string
	version, identity string
	kill              func()
}

// errRoleServerStopped says a stop came while a role's private server
// started, so the start dropped it. It is the same value as errCTONotRunning,
// which the CTO's history and stop paths match.
var errRoleServerStopped = errCTONotRunning

// startRoleOpenCode starts, or keeps, a role's private OpenCode server. The
// caller must not hold s.Mu: the launch and its polling run without the lock,
// and the server is published only if the generation did not change in
// between.
func (d *Daemon) startRoleOpenCode(ctx context.Context, s openCodeRoleServer) error {
	c := s.State
	var stop ctoStop
	s.Mu.Lock()
	if c.cmd != nil {
		select {
		case <-c.exited:
			stop = d.detachRoleOpenCodeLocked(s, "crash")
		default:
			s.Mu.Unlock()
			return nil
		}
	}
	startGen := c.gen
	s.Mu.Unlock()
	stop.run()
	launch, err := d.launchLocalRoleOpenCode(withLocalRoleLaunch(ctx), s, startGen)
	if err != nil {
		return err
	}
	s.Mu.Lock()
	if c.gen != startGen {
		s.Mu.Unlock()
		launch.kill()
		return errRoleServerStopped
	}
	if c.cmd != nil {
		s.Mu.Unlock()
		launch.kill()
		return nil
	}
	c.cmd = launch.cmd
	c.pid.Store(int64(launch.cmd.Process.Pid))
	c.exited = launch.exited
	c.base, c.password, c.version, c.identity = launch.base, launch.password, launch.version, launch.identity
	c.run = launch.run
	s.Mu.Unlock()
	launch.run.started.Store(true)
	d.Logf("%s.start harness=opencode", s.LogPrefix)
	s.changed()
	if s.Started != nil {
		s.Started()
	}
	return nil
}

// waitRoleOpenCode reaps a role's OpenCode server and logs a crash.
func (d *Daemon) waitRoleOpenCode(s openCodeRoleServer, cmd *exec.Cmd, run *ctoProcess, exited chan struct{}) {
	err := cmd.Wait()
	s.State.pid.CompareAndSwap(int64(cmd.Process.Pid), 0)
	if !run.expected.Load() {
		// Reap any children left in the private process group.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		d.Logf("%s.crash harness=opencode error=%v", s.LogPrefix, err)
		if run.started.Load() {
			d.Logf("%s.stop harness=opencode reason=crash", s.LogPrefix)
		}
	}
	close(exited)
	s.changed()
}

// detachRoleOpenCodeLocked forgets a role's OpenCode server under s.Mu and
// returns the kill and the wait for its exit, which run after s.Mu is
// released (B12). A process that already exited logs its own crash.
func (d *Daemon) detachRoleOpenCodeLocked(s openCodeRoleServer, reason string) ctoStop {
	c := s.State
	c.gen++
	if c.cmd == nil {
		return nil
	}
	intentional := false
	select {
	case <-c.exited:
	default:
		intentional = true
		c.run.expected.Store(true)
	}
	cmd, exited, run := c.cmd, c.exited, c.run
	c.clearServerLocked()
	if s.Cleared != nil {
		s.Cleared()
	}
	return ctoStop{func() {
		select {
		case <-exited:
		default:
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-exited
		}
		if intentional && run.started.Load() {
			d.Logf("%s.stop harness=opencode reason=%s", s.LogPrefix, reason)
		}
		s.changed()
	}}
}

// stopRoleOpenCode stops a role's OpenCode server. The caller does not hold
// s.Mu.
func (d *Daemon) stopRoleOpenCode(s openCodeRoleServer, reason string) {
	s.Mu.Lock()
	stop := d.detachRoleOpenCodeLocked(s, reason)
	s.Mu.Unlock()
	stop.run()
}

// errNoRoleFolder is a role server spec with no folder to run in.
var errNoRoleFolder = errors.New("the role has no folder for its private server")
