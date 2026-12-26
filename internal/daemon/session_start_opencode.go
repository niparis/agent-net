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
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/niparis/agent-net/internal/daemon/opencodeapi"
	"github.com/niparis/agent-net/internal/protocol"
)

type opencodeSessionHarness struct{}

func (opencodeSessionHarness) start(ctx context.Context, d *Daemon, in sessionStartInput) (protocol.StartedSession, error) {
	return d.launchOwnerOpenCode(ctx, in.r, in.p.FirstMessage, in.p.HerdrSocket, in.p.HerdrPaneID, in.notify, in.relayed)
}

func (opencodeSessionHarness) resume(ctx context.Context, d *Daemon, in sessionResumeInput) (protocol.StartedSession, error) {
	in.r.Type = resumedRole(in.a)
	return d.resumeOwnerOpenCode(ctx, in.r, in.socket, in.pane)
}

// attachIfLive: a conversation the daemon still holds live has nothing to
// start. The shared service keeps it loaded and its plugin stays connected. The
// gateway shows it offline because it was closed (attachLive).
func (opencodeSessionHarness) attachIfLive(ctx context.Context, d *Daemon, a protocol.AgentView) (protocol.StartedSession, bool, error) {
	ls := d.sessionByID(a.SessionID)
	if a.Worker != nil || ls == nil || !ls.plugin() || d.isOwnerStopped(ls) {
		return protocol.StartedSession{}, false, nil
	}
	if err := d.attachLive(ctx, a, ls); err != nil {
		return protocol.StartedSession{}, true, err
	}
	r := d.resumeRecord(a)
	r.Status, r.SessionID, r.Attached = "started", a.SessionID, true
	return r, true, nil
}

// beforeAttachLive lifts the close of the conversation. A role session must
// keep its unattended permission whenever it is brought back, as on every other
// resume path.
func (opencodeSessionHarness) beforeAttachLive(ctx context.Context, d *Daemon, a protocol.AgentView, ls *localSession) error {
	if err := d.ensureLiveOpenCodeRole(ctx, a, ls); err != nil {
		return err
	}
	if err := d.reopenOpenCodeSession(ctx, a.SessionID, ls.info.NativeID); err != nil {
		return fmt.Errorf("cannot reopen the session at the gateway: %w", err)
	}
	return nil
}

func (opencodeSessionHarness) wake(ctx context.Context, d *Daemon, a protocol.AgentView, _ string, autonomy bool) error {
	return d.runAutonomyWake(ctx, a, autonomy, d.wakeOpenCode)
}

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
	unattended := r.FullPower || r.Type == "merger"
	if !resume && unattended {
		request["permissions"] = openCodeUnattendedPermissions()
	}
	if !resume {
		message = joinBlocks(roleInstructionsBlock(r.InitialPrompt, r.RoleSkills), message)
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
	if err := d.reservePendingStartAgent(ctx, r); err != nil {
		return protocol.StartedSession{}, err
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
		if r.Resumes != "" {
			if err := d.reopenOpenCodeSession(ctx, r.Resumes, r.NativeID); err != nil {
				return protocol.StartedSession{}, fmt.Errorf("cannot reopen the session at the gateway: %w", err)
			}
		}
		if r.SessionID, err = d.registerOpenCodeSession(r); err != nil {
			return protocol.StartedSession{}, err
		}
		plan := openCodeAttachPlan(bin, service.URL, r.NativeID, service.Password, r)
		opened := d.viewPlan("opencode:"+r.NativeID, r.Project, false, plan)
		r.Status = "started"
		r.EnterPlan = &opened
		d.recordStartedSession(r)
		// An OpenCode session that could not be opened under the old
		// native ID is a new conversation: move the old work to it.
		d.adoptResumedSession(ctx, r.Resumes, r.SessionID)
		return r, nil
	}
	d.recordStartedSession(r)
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
		if startErr == nil {
			r.SessionID, startErr = d.registerOpenCodeSession(r)
		}
		if startErr == nil {
			d.noteRequestedModel("opencode", r.NativeID, r.Model)
			startErr = d.startRegistered(cctx, &r)
		}
		if startErr == nil && r.AgentID != "" {
			sendFirst()
		}
		if startErr != nil {
			r.Status, r.Error = "failed", startErr.Error()
		} else {
			if bin, err := d.harnessBinary("opencode"); err == nil {
				d.showStart(&r, openCodeAttachPlan(bin, service.URL, r.NativeID, service.Password, r), startView{socket: socket, pane: pane, relayed: relayed})
			}
			r.Status = "started"
		}
		d.finishStartedSession(r, notify)
	}(r)
	return r, nil
}

// registerOpenCodeSession inserts or reuses the session row for the native ID
// returned by OpenCode and registers it with the gateway immediately. A later
// plugin hello binds its connection to that row by native ID.
func (d *Daemon) registerOpenCodeSession(r protocol.StartedSession) (string, error) {
	repo, noProject := d.sessionRepo(r.Path, true)
	title := d.pluginTitle(r.Project, r.Path)
	k := key("opencode", r.NativeID)
	d.mu.Lock()
	ls := d.sessions[k]
	if ls == nil {
		ls = &localSession{
			reportedMode: protocol.ModeUnknown,
			info: protocol.SessionInfo{
				Harness:   "opencode",
				NativeID:  r.NativeID,
				Cwd:       r.Path,
				Name:      title,
				Status:    "idle",
				Delivery:  "plugin",
				Repo:      repo,
				NoProject: noProject,
				Mode:      protocol.ModeUnknown,
				Model:     protocol.CleanModel(r.Model),
			},
		}
		d.sessions[k] = ls
	}
	if r.Model != "" {
		ls.requestedModel = r.Model
	}
	d.mu.Unlock()
	d.pushSession(ls)
	sid := d.currentSessionID(ls)
	if sid == "" {
		if last := d.lastUpsertError(ls); last != "" {
			return "", errors.New(last)
		}
		return "", errors.New("the daemon did not register the OpenCode session")
	}
	return sid, nil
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

var openCodeAllowAllRule = ctoPermission{Action: "*", Resource: "*", Effect: "allow"}

// openCodeUnattendedPermissions is the session-level allow-all rule for
// unattended roles on the owner's shared OpenCode service.
func openCodeUnattendedPermissions() []ctoPermission {
	return []ctoPermission{openCodeAllowAllRule}
}

// wakeOpenCode loads the saved session in the owner's OpenCode service, in the
// session's folder, so the plugin registers it again. It never creates a
// session and never opens a viewer.
func (d *Daemon) wakeOpenCode(ctx context.Context, a protocol.AgentView) error {
	read, err := d.loadOpenCodeSession(ctx, a.Cwd, a.NativeID, resumedRole(a))
	if err != nil {
		return err
	}
	if _, err := read(opencodeapi.Location, ""); err != nil {
		return err
	}
	return d.waitWokenSession(ctx, "opencode", a)
}

// loadOpenCodeSession loads a saved session in the owner's service, in its
// folder, and gives a role session its unattended permission. read asks the
// service for another operation in that folder.
func (d *Daemon) loadOpenCodeSession(ctx context.Context, cwd, nativeID, role string) (read func(opencodeapi.Operation, string) ([]byte, error), err error) {
	service, err := d.ownerOpenCodeService()
	if err != nil {
		return nil, fmt.Errorf("the OpenCode service is not running on %s", d.cfg.Hostname)
	}
	routes, err := d.discoverOpenCodeRoutes(ctx, service.URL, service.Password, "", service.identity)
	if err != nil {
		return nil, fmt.Errorf("cannot reach the OpenCode service: %w", err)
	}
	api := openCodeWorkerAPI(ctx, service.URL, service.Password)
	directory := strings.ReplaceAll(url.QueryEscape(cwd), "+", "%20")
	read = func(op opencodeapi.Operation, id string) ([]byte, error) {
		path, err := routes.Path(op, id)
		if err != nil {
			return nil, err
		}
		body, code, err := api(op.Method(), path, nil, "x-opencode-directory", directory)
		if err != nil {
			return nil, errors.New("cannot reach the OpenCode service")
		}
		if code != http.StatusOK {
			return nil, fmt.Errorf("OpenCode refused to load the session (HTTP %d)", code)
		}
		return body, nil
	}
	body, err := read(opencodeapi.GetSession, nativeID)
	if err == nil && role != "" {
		err = ensureOpenCodeUnattendedPermissions(api, routes, nativeID, directory, body)
	}
	return read, err
}

// ensureLiveOpenCodeRole runs the same permission read and patch as a wake or
// resume does, for a role session the shared service already holds. An
// ordinary session has nothing to check.
func (d *Daemon) ensureLiveOpenCodeRole(ctx context.Context, a protocol.AgentView, ls *localSession) error {
	if resumedRole(a) == "" {
		return nil
	}
	_, err := d.loadOpenCodeSession(ctx, firstNonEmpty(a.Cwd, ls.info.Cwd), firstNonEmpty(a.NativeID, ls.info.NativeID), resumedRole(a))
	return err
}

// recordOpenCodeStop marks an OpenCode session as stopped by the owner, in
// memory and in the state database. The time is the clock of the OpenCode
// plugin (Unix milliseconds), so a later hello can tell a turn after the stop
// from the last turn before it.
func (d *Daemon) recordOpenCodeStop(ls *localSession) {
	d.markOwnerStop(ls, true)
	at := time.Now().UnixMilli()
	d.mu.Lock()
	harness, native := ls.info.Harness, ls.info.NativeID
	if d.ownerStopped == nil {
		d.ownerStopped = map[string]int64{}
	}
	d.ownerStopped[key(harness, native)] = at
	d.mu.Unlock()
	if d.st == nil {
		return
	}
	if err := d.st.saveOwnerStopped(harness, native, at); err != nil {
		d.Logf("session.stop: could not keep the stop of %s/%s: %v", harness, native, err)
	}
}

// isOwnerStopped reports whether the owner or CTO explicitly stopped ls.
func (d *Daemon) isOwnerStopped(ls *localSession) bool {
	if ls == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return ls.ownerStopped
}

// ownerStoppedAt is when the owner stopped the session, or false for a session
// the owner did not stop (or used again since).
func (d *Daemon) ownerStoppedAt(harness, native string) (int64, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	at, ok := d.ownerStopped[key(harness, native)]
	return at, ok
}

// liftOpenCodeStop ends the stop mark of a session: the owner opened it again,
// or a turn started in it. It does nothing for a session that is not marked.
func (d *Daemon) liftOpenCodeStop(harness, native string) {
	d.mu.Lock()
	if ls := d.sessions[key(harness, native)]; ls != nil {
		ls.ownerStopped = false
	}
	_, marked := d.ownerStopped[key(harness, native)]
	delete(d.ownerStopped, key(harness, native))
	d.mu.Unlock()
	if !marked || d.st == nil {
		return
	}
	if err := d.st.clearOwnerStopped(harness, native); err != nil {
		d.Logf("session: could not lift the stop of %s/%s: %v", harness, native, err)
	}
}

// reopenOpenCodeSession ends a close of an OpenCode session, at the gateway and
// here.
func (d *Daemon) reopenOpenCodeSession(ctx context.Context, sessionID, nativeID string) error {
	if _, err := d.call(ctx, "session.remove", protocol.SessionRemove{SessionID: sessionID, Reopen: true}); err != nil {
		return err
	}
	d.liftOpenCodeStop("opencode", nativeID)
	return nil
}

// stopOpenCodeViewers closes any pane agent-net hosts for the session and ends
// any attached `opencode --server <serviceURL> --session <nativeID>` viewer
// processes owned by the current user. Panes in the owner's herdr are left
// untouched (decision 0154); only their viewer process is signalled.
func (d *Daemon) stopOpenCodeViewers(ctx context.Context, sessionID, nativeID, serviceURL string) int {
	closed := 0
	for _, viewKey := range []string{sessionID, "opencode:" + nativeID} {
		if viewKey == "" || viewKey == "opencode:" {
			continue
		}
		d.herdrOpenMu.Lock()
		old, ok := d.herdrOpened[viewKey]
		if ok {
			delete(d.herdrOpened, viewKey)
		}
		d.herdrOpenMu.Unlock()
		if !ok || old.bin == "" || old.pane == "" || !d.isAgentNetHerdr(old.bin, old.socket) {
			continue
		}
		if _, err := d.herdrRun(old.bin, old.socket, "pane", "close", old.pane); err != nil {
			d.Logf("opencode.stop: could not close hosted pane %s for %s: %v", old.pane, sessionID, err)
			continue
		}
		closed++
	}
	if serviceURL == "" || nativeID == "" {
		return closed
	}
	type viewerTarget struct {
		pid   int
		token string
	}
	self, uid := os.Getpid(), os.Getuid()
	var targets []viewerTarget
	for _, pid := range processList() {
		if pid <= 1 || pid == self {
			continue
		}
		if !openCodeSessionViewer(processArgs(pid), serviceURL, nativeID) {
			continue
		}
		v, err := readProcView(pid)
		if err != nil || v.UID != uid || v.Zombie {
			continue
		}
		tok, live := procToken(pid)
		if !live || tok == "" {
			continue
		}
		targets = append(targets, viewerTarget{pid: pid, token: tok})
	}
	if len(targets) == 0 {
		return closed
	}
	same := func(t viewerTarget) bool { now, live := procToken(t.pid); return live && now == t.token }
	signalled := 0
	for _, t := range targets {
		if same(t) {
			if err := syscall.Kill(t.pid, syscall.SIGTERM); err == nil {
				signalled++
			}
		}
	}
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
wait:
	for {
		alive := false
		for _, t := range targets {
			if same(t) {
				alive = true
				break
			}
		}
		if !alive {
			break
		}
		select {
		case <-ctx.Done():
			break wait
		case <-tick.C:
		case <-timer.C:
			for _, t := range targets {
				if same(t) {
					_ = syscall.Kill(t.pid, syscall.SIGKILL)
				}
			}
			break wait
		}
	}
	return closed + signalled
}

func (opencodeSessionHarness) stop(ctx context.Context, d *Daemon, in sessionStopInput) (protocol.SessionStopResult, error) {
	no := func(err error) (protocol.SessionStopResult, error) { return protocol.SessionStopResult{}, err }
	ls, info, name, id := in.ls, in.info, in.name, in.id
	if info.Mode == protocol.ModeForeground {
		d.Logf("opencode.stop session=%s native=%s mode=foreground", id, info.NativeID)
		return d.stopTerminalResult(ctx, in)
	}
	service, err := d.ownerOpenCodeService()
	if err != nil {
		return no(fmt.Errorf("the OpenCode service is not running on %s", d.hostName()))
	}
	if info.Status == "busy" {
		if info.NativeID == "" {
			return no(errors.New("OpenCode session ID is missing"))
		}
		routes, err := d.discoverOpenCodeRoutes(ctx, service.URL, service.Password, "", service.identity)
		if err != nil {
			return no(fmt.Errorf("could not discover OpenCode routes: %w", err))
		}
		path, err := routes.Path(opencodeapi.Interrupt, info.NativeID)
		if err != nil {
			return no(err)
		}
		api := openCodeWorkerAPI(ctx, service.URL, service.Password)
		directory := strings.ReplaceAll(url.QueryEscape(info.Cwd), "+", "%20")
		_, status, err := api(opencodeapi.Interrupt.Method(), path, nil, "x-opencode-directory", directory)
		if err == nil && status == http.StatusNotFound {
			if fallback, ok := routes.InterruptFallback(info.NativeID); ok {
				_, status, err = api(opencodeapi.Interrupt.Method(), fallback, nil, "x-opencode-directory", directory)
			}
		}
		if err != nil {
			return no(fmt.Errorf("could not interrupt the OpenCode turn: %w", err))
		}
		if status < 200 || status >= 300 {
			return no(routes.HTTPError(opencodeapi.Interrupt, status))
		}
	}
	d.mu.Lock()
	ls.info.OpenCodeActivity = 0
	ls.info.Status = "idle"
	d.mu.Unlock()
	// The conversation stays loaded in the shared service and its plugin
	// stays connected, so the stop must outlive this connection and this
	// daemon: the mark is what keeps the daemon from starting a turn here.
	d.recordOpenCodeStop(ls)
	if _, err := d.call(ctx, "session.remove", protocol.SessionRemove{SessionID: id, Closed: true}); err != nil {
		d.liftOpenCodeStop("opencode", info.NativeID)
		d.Logf("opencode.stop session=%s native=%s failed=%v", id, info.NativeID, err)
		return no(err)
	}
	viewers := d.stopOpenCodeViewers(ctx, id, info.NativeID, service.URL)
	d.recordSessionEnd(id)
	d.Logf("opencode.stop session=%s native=%s viewers=%d", id, info.NativeID, viewers)
	in.result.Note = "Closed " + name + ". The conversation is kept; press v to see ended sessions and Enter to reopen it."
	return in.result, nil
}
