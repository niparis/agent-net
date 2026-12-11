package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/niparis/agent-net/internal/daemon/opencodeapi"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

type openCodeService struct {
	URL      string `json:"url"`
	Password string `json:"password"`
	identity string
}

func ownerOpenCodeServicePath(homeDir string) (string, error) {
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" {
		home := homeDir
		if home == "" {
			var err error
			home, err = os.UserHomeDir()
			if err != nil {
				return "", err
			}
		}
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "opencode", "service.json"), nil
}

// Only the owner's loopback service may receive its password. Never include
// service.json contents, HTTP response bodies or transport errors in notices.
func ownerOpenCodeService() (openCodeService, error) {
	return ownerOpenCodeServiceForHome("")
}

func (d *Daemon) ownerOpenCodeService() (openCodeService, error) {
	var home string
	if d != nil {
		home = d.cfg.HomeDir
	}
	return ownerOpenCodeServiceForHome(home)
}

func ownerOpenCodeServiceForHome(homeDir string) (openCodeService, error) {
	var service openCodeService
	path, err := ownerOpenCodeServicePath(homeDir)
	if err != nil {
		return service, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return service, err
	}
	if len(data) > 16384 || json.Unmarshal(data, &service) != nil {
		return service, errors.New("invalid OpenCode service record")
	}
	if stat, statErr := os.Stat(path); statErr == nil {
		service.identity = fmt.Sprintf("%d/%d", stat.ModTime().UnixNano(), stat.Size())
	}
	u, err := url.Parse(service.URL)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return service, errors.New("invalid OpenCode service address")
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || !ip.IsLoopback() {
		return service, errors.New("OpenCode service address is not loopback")
	}
	service.URL = strings.TrimRight(service.URL, "/")
	return service, nil
}

// openCodeAttachPlan is the plan that attaches a terminal to an OpenCode session
// on its server. The password is in the environment, not on the command line.
func openCodeAttachPlan(bin, server, session, password string, r protocol.StartedSession) protocol.EnterPlan {
	return protocol.EnterPlan{Argv: []string{bin, "--server", server, "--session", session}, Dir: r.Path, Host: r.Hostname, Env: map[string]string{"OPENCODE_SERVER_PASSWORD": password}, Note: "Press ctrl+] to come back here; the session keeps running."}
}

// relayed says the owner approved the start from another machine; see
// launchOwnerClaude.
func (d *Daemon) launchOwnerOpenCode(ctx context.Context, r protocol.StartedSession, message, socket, pane string, notify, relayed bool) (result protocol.StartedSession, startErr error) {
	return d.startOwnerOpenCode(ctx, r, message, socket, pane, notify, relayed, false)
}

func (d *Daemon) resumeOwnerOpenCode(ctx context.Context, r protocol.StartedSession, socket, pane string) (protocol.StartedSession, error) {
	return d.startOwnerOpenCode(ctx, r, "", socket, pane, false, false, true)
}

func (d *Daemon) startOwnerOpenCode(ctx context.Context, r protocol.StartedSession, message, socket, pane string, notify, relayed, resume bool) (result protocol.StartedSession, startErr error) {
	defer func() {
		if startErr != nil {
			d.failStartAgent(r)
		}
	}()
	down := fmt.Errorf("the OpenCode service is not running on %s", d.cfg.Hostname)
	service, err := d.ownerOpenCodeService()
	if err != nil {
		return protocol.StartedSession{}, down
	}
	// The location must be in the body. OpenCode 2.2 and 2.3 ignore the
	// x-opencode-directory header on create session and use the service's own
	// folder, which is the home folder for the owner's shared service. The
	// header stays for versions that read it.
	request := map[string]any{"title": r.Project, "location": map[string]string{"directory": r.Path}}
	unattended := r.FullPower || r.Type == "chief" || r.Type == "merger"
	if !resume && unattended {
		request["permissions"] = openCodeUnattendedPermissions()
	}
	if !resume {
		if agent := openCodeRoleAgentName(toolcatalog.Role(r.MCPProfile), ""); agent != "" {
			request["agent"] = agent
		}
	}
	if !resume {
		if extra := roleInstructionsBlock(r.InitialPrompt, r.RoleSkills); extra != "" {
			if message != "" {
				message = extra + "\n\n" + message
			} else {
				message = extra
			}
		}
	}
	if r.Model != "" {
		provider, model, ok := strings.Cut(r.Model, "/")
		if !ok || provider == "" || model == "" {
			return protocol.StartedSession{}, errors.New("OpenCode model must look like provider/model")
		}
		base, level := protocol.SplitModelLevel(model)
		selected := map[string]string{"providerID": provider, "id": base}
		if level != "" {
			selected["variant"] = level
		}
		request["model"] = selected
	}
	directory := strings.ReplaceAll(url.QueryEscape(r.Path), "+", "%20")
	if r.AgentID != "" {
		if err := d.reserveStartAgent(ctx, "opencode", "", r.AgentID, r.ID, r.Path, r.Project); err != nil {
			return protocol.StartedSession{}, err
		}
	}
	routes, err := d.discoverOpenCodeRoutes(ctx, service.URL, service.Password, "", service.identity)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return protocol.StartedSession{}, down
		}
		return protocol.StartedSession{}, err
	}
	api := openCodeWorkerAPI(ctx, service.URL, service.Password)
	op, id := opencodeapi.CreateSession, ""
	if resume {
		op, id = opencodeapi.GetSession, r.NativeID
		request = nil
	}
	endpoint, err := routes.Path(op, id)
	if err != nil {
		return protocol.StartedSession{}, err
	}
	body, code, err := api(op.Method(), endpoint, request, "x-opencode-directory", directory)
	if err != nil {
		return protocol.StartedSession{}, down
	}
	if code != http.StatusOK && code != http.StatusCreated {
		return protocol.StartedSession{}, fmt.Errorf("OpenCode refused the session (HTTP %d)", code)
	}
	var created struct {
		Data struct {
			ID          string          `json:"id"`
			Permissions []ctoPermission `json:"permissions"`
			Location    struct {
				Directory string `json:"directory"`
			} `json:"location"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &created) != nil || created.Data.ID == "" {
		return protocol.StartedSession{}, errors.New("OpenCode answered without a session ID")
	}
	if !resume && unattended {
		rules := created.Data.Permissions
		if len(rules) != 1 || rules[0] != openCodeAllowAllRule {
			return protocol.StartedSession{}, errors.New("OpenCode did not confirm the unattended role's permissions")
		}
	}
	if resume && unattended {
		if err := ensureOpenCodeUnattendedPermissions(api, routes, r.NativeID, directory, body); err != nil {
			return protocol.StartedSession{}, err
		}
	}
	// An older service may omit the location; the header and the start path
	// still decide it. When the service reports one, it must be the folder
	// the caller asked for, or the session would be filed under another
	// project.
	if dir := created.Data.Location.Directory; !resume && dir != "" && !sameDir(dir, r.Path) {
		return protocol.StartedSession{}, fmt.Errorf("OpenCode created the session in %s instead of %s", dir, r.Path)
	}
	r.NativeID = created.Data.ID
	if err := d.bindRepoStart(ctx, r); err != nil {
		return protocol.StartedSession{}, err
	}
	if r.AgentID != "" {
		if err := d.reserveStartAgent(ctx, "opencode", r.NativeID, r.AgentID, r.ID, r.Path, r.Project); err != nil {
			return protocol.StartedSession{}, err
		}
	}
	if resume {
		bin, err := d.harnessBinary("opencode")
		if err != nil {
			return protocol.StartedSession{}, err
		}
		plan := openCodeAttachPlan(bin, service.URL, r.NativeID, service.Password, r)
		opened := d.viewPlan("opencode:"+r.NativeID, r.Project, false, plan)
		r.Status = "started"
		r.EnterPlan = &opened
		d.mu.Lock()
		if d.startedSessions == nil {
			d.startedSessions = make(map[string]protocol.StartedSession)
		}
		d.startedSessions[r.ID] = r
		d.mu.Unlock()
		d.wg.Add(1)
		go func(r protocol.StartedSession) {
			defer d.wg.Done()
			wait, cancel := context.WithTimeout(d.ctoCtx, d.workerSettings("").StartTimeout)
			defer cancel()
			ticker := time.NewTicker(25 * time.Millisecond)
			defer ticker.Stop()
			for {
				d.mu.Lock()
				if ls := d.sessions[key("opencode", r.NativeID)]; ls != nil {
					r.SessionID = ls.sessionID
				}
				if r.SessionID != "" {
					d.startedSessions[r.ID] = r
				}
				d.mu.Unlock()
				if r.SessionID != "" {
					// An OpenCode session that could not be opened under the old
					// native ID is a new conversation: move the old work to it.
					d.adoptResumedSession(wait, r.Resumes, r.SessionID)
					return
				}
				select {
				case <-wait.Done():
					d.Logf("OpenCode resumed viewer opened; session registration is still pending")
					return
				case <-ticker.C:
				}
			}
		}(r)
		return r, nil
	}
	d.mu.Lock()
	if d.startedSessions == nil {
		d.startedSessions = make(map[string]protocol.StartedSession)
	}
	d.startedSessions[r.ID] = r
	d.mu.Unlock()
	d.wg.Add(1)
	go func(r protocol.StartedSession) {
		defer d.wg.Done()
		cctx, cancel := context.WithTimeout(d.ctoCtx, d.workerSettings("").StartTimeout)
		defer cancel()
		var startErr error
		sendFirst := func() {
			if message == "" {
				return
			}
			// OpenCode 2.2 queues user turns through /prompt, as for the CTO.
			promptPath, err := routes.Path(opencodeapi.Prompt, r.NativeID)
			if err != nil {
				startErr = err
				return
			}
			api := openCodeWorkerAPI(cctx, service.URL, service.Password)
			_, status, err := api(opencodeapi.Prompt.Method(), promptPath, map[string]string{"text": message, "delivery": "queue"}, "x-opencode-directory", directory)
			if err != nil {
				startErr = errors.New("could not send the first message to OpenCode")
			} else if status < 200 || status >= 300 {
				startErr = fmt.Errorf("OpenCode refused the first message (HTTP %d)", status)
			}
		}
		if r.AgentID == "" {
			sendFirst()
		}
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for startErr == nil {
			d.mu.Lock()
			if ls := d.sessions[key("opencode", r.NativeID)]; ls != nil {
				r.SessionID = ls.sessionID
			}
			d.mu.Unlock()
			if r.SessionID != "" {
				break
			}
			select {
			case <-cctx.Done():
				startErr = errors.New("the daemon did not register the OpenCode session")
			case <-ticker.C:
			}
		}
		if startErr == nil {
			d.noteRequestedModel("opencode", r.NativeID, r.Model)
			d.applyStartName(cctx, &r)
			startErr = d.checkStartAgent(cctx, r)
		}
		if startErr == nil && r.AgentID != "" {
			sendFirst()
		}
		if startErr != nil {
			d.releaseRepoStart(r)
			r.Status, r.Error = "failed", startErr.Error()
			d.failStartAgent(r)
		} else {
			if bin, err := d.harnessBinary("opencode"); err == nil {
				d.showStart(&r, protocol.EnterPlan{Argv: []string{bin, "--server", service.URL, "--session", r.NativeID}, Dir: r.Path, Host: r.Hostname,
					Env:  map[string]string{"OPENCODE_SERVER_PASSWORD": service.Password},
					Note: "Press ctrl+] to come back here; the session keeps running."}, startView{socket: socket, pane: pane, relayed: relayed})
			}
			r.Status = "started"
		}
		// Report a failure before the failed state is visible; see launchOwnerClaude.
		if r.Status == "failed" {
			d.startFailed(r, notify)
		}
		d.mu.Lock()
		d.startedSessions[r.ID] = r
		d.mu.Unlock()
		if r.Status == "started" && notify {
			d.notifySessionStart(r)
		}
	}(r)
	return r, nil
}

// ensureOpenCodeUnattendedPermissions installs the allow-all rule on a session.
func ensureOpenCodeUnattendedPermissions(api opencodeAPI, routes opencodeapi.Routes, id, directory string, body []byte) error {
	return ensureOpenCodePermissions(api, routes, id, directory, body, openCodeUnattendedPermissions())
}

// The session's last matching rule wins. A hand-adopted role or a worker
// session created before the rule existed may not have it yet, so install it
// before the session can take another message. The session must end with the
// wanted rules, in order.
func ensureOpenCodePermissions(api opencodeAPI, routes opencodeapi.Routes, id, directory string, body []byte, want []ctoPermission) error {
	var session struct {
		Data struct {
			Permissions []ctoPermission `json:"permissions"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &session) != nil {
		return errors.New("OpenCode answered without the session's permissions")
	}
	rules := session.Data.Permissions
	if endsWithRules(rules, want) {
		return nil
	}
	path, err := routes.Path(opencodeapi.GetSession, id)
	if err != nil {
		return err
	}
	_, status, err := api(http.MethodPatch, path, map[string]any{"permissions": append(rules[:len(rules):len(rules)], want...)}, "x-opencode-directory", directory)
	if err != nil || status/100 != 2 {
		return fmt.Errorf("OpenCode could not set the session's permissions (HTTP %d)", status)
	}
	path, err = routes.Path(opencodeapi.GetSession, id)
	if err != nil {
		return err
	}
	body, status, err = api(opencodeapi.GetSession.Method(), path, nil, "x-opencode-directory", directory)
	session.Data.Permissions = nil
	if err != nil || status/100 != 2 || json.Unmarshal(body, &session) != nil {
		return errors.New("OpenCode could not confirm the session's permissions")
	}
	if !endsWithRules(session.Data.Permissions, want) {
		return errors.New("OpenCode did not confirm the session's permissions")
	}
	return nil
}

func endsWithRules(rules, tail []ctoPermission) bool {
	return len(rules) >= len(tail) && slices.Equal(rules[len(rules)-len(tail):], tail)
}

// Shared OpenCode role launch helpers (decision 0203). Both the owner's shared
// OpenCode service (startOwnerOpenCode) and a role's private OpenCode server
// (launchLocalRoleOpenCode) take their agent name, permissions and CTO MCP
// server definition from here.

const ctoOpenCodeMCPName = "agent-net-cto"

var openCodeAllowAllRule = ctoPermission{Action: "*", Resource: "*", Effect: "allow"}

// openCodeUnattendedPermissions is the session-level allow-all rule for
// unattended roles on the owner's shared OpenCode service.
func openCodeUnattendedPermissions() []ctoPermission {
	return []ctoPermission{openCodeAllowAllRule}
}

// openCodeRoleAgentName returns the OpenCode agent name for a role's MCP
// profile, falling back to roleName for private role servers.
func openCodeRoleAgentName(profile toolcatalog.Role, roleName string) string {
	if profile == toolcatalog.RoleCTO {
		return string(toolcatalog.RoleCTO)
	}
	return roleName
}

// openCodeRoleAgentPermissions returns the agent-level OpenCode permission
// rules for a private role server. The CTO profile keeps OpenCode's built-in
// defaults while allowing its private MCP namespace and .env reads (decision
// 0171); other full-power roles allow all actions.
func openCodeRoleAgentPermissions(profile toolcatalog.Role, fullPower bool) []ctoPermission {
	if profile == toolcatalog.RoleCTO {
		return ctoPermissions()
	}
	if fullPower {
		return openCodeUnattendedPermissions()
	}
	return nil
}

// ctoProfileOpenCodeMCP is the local MCP server definition for the CTO profile
// in OpenCode.
func (d *Daemon) ctoProfileOpenCodeMCP() map[string]any {
	return map[string]any{
		"type":        "local",
		"command":     []string{d.cfg.Exe, "cto-mcp"},
		"environment": map[string]string{"AGENT_NET_SOCKET": d.cfg.SocketPath},
	}
}

// applyOpenCodeRoleConfig writes a roleSpec's OpenCode agent definition and
// MCP server into a private OpenCode server config map.
func (d *Daemon) applyOpenCodeRoleConfig(spec roleSpec, cfg map[string]any) {
	if agentName := openCodeRoleAgentName(spec.MCPProfile, spec.Name); agentName != "" {
		desc := "The owner's " + spec.Name
		if spec.MCPProfile == toolcatalog.RoleCTO {
			desc = "The owner's CTO"
		}
		agent := map[string]any{
			"mode":        "primary",
			"description": desc,
		}
		if system := roleInstructionsBlock(spec.InitialPrompt, spec.Skills); system != "" {
			agent["system"] = system
		}
		if perms := openCodeRoleAgentPermissions(spec.MCPProfile, spec.FullPower); len(perms) > 0 {
			agent["permissions"] = perms
		}
		cfg["agents"] = map[string]any{agentName: agent}
	}
	if spec.MCPProfile == toolcatalog.RoleCTO {
		cfg["mcp"] = map[string]any{
			"servers": map[string]any{
				ctoOpenCodeMCPName: d.ctoProfileOpenCodeMCP(),
			},
		}
	}
}

// openCodeRoleConfigData is the project configuration of a role's private
// OpenCode server: the owner's general settings without plugins, agents, MCP
// servers, permissions or instructions (ctoOwnerConfig), then the role's own
// agent and MCP server. It belongs only to that private server.
func (d *Daemon) openCodeRoleConfigData(spec roleSpec, label, config string) ([]byte, error) {
	ownerConfig, configErr := ctoOwnerConfig(config)
	if configErr != nil {
		if d.log != nil {
			d.log.Printf("%s config: %v; using private defaults", label, configErr)
		}
		ownerConfig = make(map[string]any)
	}
	d.applyOpenCodeRoleConfig(spec, ownerConfig)
	return json.Marshal(ownerConfig)
}

// launchLocalRoleOpenCode starts the private OpenCode server of a role through
// serveOpenCodePrivate, the launcher of every private OpenCode server. Only
// the local daemon's role engine may call it: the server carries the role's
// MCP profile, full power, skills and prompt, which validateRoleStartOptions
// keeps from every other caller. The engine publishes the server it returns;
// a stop that moves the role's generation past startGen ends the launch.
func (d *Daemon) launchLocalRoleOpenCode(ctx context.Context, s openCodeRoleServer, startGen uint64) (openCodeRoleLaunch, error) {
	if !isLocalRoleLaunch(ctx) {
		return openCodeRoleLaunch{}, fmt.Errorf("%s is reserved for local daemon role launches", s.Label)
	}
	spec := s.Spec()
	if err := validateRoleServerOptions(ctx, spec); err != nil {
		return openCodeRoleLaunch{}, err
	}
	if spec.Folder == nil || spec.Folder() == "" {
		return openCodeRoleLaunch{}, errNoRoleFolder
	}
	dir := spec.Folder()
	bin, err := d.harnessBinary("opencode")
	if err != nil {
		return openCodeRoleLaunch{}, err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return openCodeRoleLaunch{}, err
	}
	data, state := filepath.Join(dir, "data"), filepath.Join(dir, "state")
	if err = copyOpenCodeAuth(ctx, bin, data, state); err != nil {
		return openCodeRoleLaunch{}, err
	}
	config, cache := filepath.Join(dir, "config"), filepath.Join(dir, "cache")
	for _, path := range []string{state, config, cache} {
		if err = os.MkdirAll(path, 0700); err != nil {
			return openCodeRoleLaunch{}, err
		}
	}
	configData, err := d.openCodeRoleConfigData(spec, s.Label, config)
	if err != nil {
		return openCodeRoleLaunch{}, err
	}
	if err = os.WriteFile(filepath.Join(dir, "opencode.json"), configData, 0600); err != nil {
		return openCodeRoleLaunch{}, err
	}
	// The role's node takes its skills in its per-process config (decision
	// 0169, task 4), which adds to the file above. A set that could not be
	// built leaves the process config empty.
	skillsConfig := d.openCodeSkillsConfig(ctx, skillNode{Agent: openCodeRoleAgentName(spec.MCPProfile, spec.Name)}, "")
	pass := protocol.NewToken()
	logf, err := os.OpenFile(filepath.Join(dir, "opencode.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return openCodeRoleLaunch{}, err
	}
	defer logf.Close()
	startup, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	env := roleProcessEnv(spec.MCPProfile, map[string]string{"XDG_DATA_HOME": data, "XDG_STATE_HOME": state, "XDG_CONFIG_HOME": config, "OPENCODE_CONFIG": "", "OPENCODE_CONFIG_CONTENT": skillsConfig, "OPENCODE_CONFIG_DIR": "", "XDG_CACHE_HOME": cache, "OPENCODE_SERVER_PASSWORD": pass, "AGENT_NET_WORKER": "", "AGENT_NET_WORKER_SESSION_FILE": "", "AGENT_NET_SOCKET": ""})
	l := openCodeRoleLaunch{password: pass}
	l.kill = func() {
		if l.cmd == nil {
			return
		}
		select {
		case <-l.exited:
		default:
			l.run.expected.Store(true)
			_ = syscall.Kill(-l.cmd.Process.Pid, syscall.SIGKILL)
			<-l.exited
		}
		l.cmd, l.exited, l.run = nil, nil, nil
	}
	_, err = d.serveOpenCodePrivate(startup, openCodeServe{
		label: s.Label, password: pass,
		spawn: func(attempt, port int) (string, string, string, error) {
			cmd := exec.Command(bin, "serve", "--hostname", "127.0.0.1", "--port", strconv.Itoa(port))
			cmd.Dir = dir
			cmd.Env = workerEnv(os.Environ(), env)
			cmd.Stdout, cmd.Stderr = logf, logf
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			if err := cmd.Start(); err != nil {
				return "", "", "", fmt.Errorf("start %s: %w", s.Label, err)
			}
			l.cmd, l.exited, l.run = cmd, make(chan struct{}), &ctoProcess{}
			l.base, l.version = portURL(port), d.openCodeVersion()
			l.identity = fmt.Sprintf("%s:%d:%d", s.LogPrefix, cmd.Process.Pid, attempt)
			go d.waitRoleOpenCode(s, cmd, l.run, l.exited)
			return l.base, l.version, l.identity, nil
		},
		setVersion: func(v string) { l.version = v },
		gone: func() bool {
			s.Mu.Lock()
			stopped := s.State.gen != startGen
			s.Mu.Unlock()
			if stopped {
				cancel()
				return true
			}
			select {
			case <-l.exited:
				return true
			default:
				return false
			}
		},
		kill: func(string) { l.kill() },
		ready: func(info []byte) error {
			if s.Ready == nil {
				return nil
			}
			return s.Ready(startup, l.base, pass, &l.version, l.identity, info)
		},
	})
	if err != nil {
		l.kill()
		return openCodeRoleLaunch{}, err
	}
	return l, nil
}
