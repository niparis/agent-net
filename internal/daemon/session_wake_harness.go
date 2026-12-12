package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/niparis/agent-net/internal/daemon/opencodeapi"
	"github.com/niparis/agent-net/internal/protocol"
)

// wakeCall is one session wake in flight. Later wakes of the same session
// wait for it and share its result.
type wakeCall struct {
	done chan struct{}
	err  error
}

// wakeSession resumes an offline owner session so queued messages can be
// delivered. Claude keeps its own rules (session_wake.go). Codex, OpenCode and
// agy are woken only when the gateway says the agent's autonomy is wake. Pi
// cannot be woken: its rpc mode cannot open an existing session. A wake never
// starts a new session, never touches workers, and opens no view. Only agy gets
// a pane (wakeAgy).
//
// A session runs one wake at a time. The gateway shows a woken session offline
// until it registers, so a second wake in that window would start a second
// copy of the same agent. It joins the first wake instead. A session this
// daemon already holds live is not started again, but it is registered with
// the gateway again: the gateway asks for a wake only for a session it shows
// offline, so a live one here means the two disagree (attachLive).
func (d *Daemon) wakeSession(ctx context.Context, id, token string, autonomy bool) error {
	if ls := d.sessionByID(id); ls != nil {
		d.Logf("session wake: %s is already live here; registering it with the gateway again", id)
		a, err := d.agentView(ctx, id)
		if err != nil {
			return fmt.Errorf("cannot read the session at the gateway: %w", err)
		}
		return d.attachLive(ctx, a, ls)
	}
	d.wakeMu.Lock()
	if call, ok := d.wakes[id]; ok {
		d.wakeMu.Unlock()
		d.Logf("session wake: %s is already being woken; waiting for that wake", id)
		select {
		case <-call.done:
			return call.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if d.wakes == nil {
		d.wakes = make(map[string]*wakeCall)
	}
	call := &wakeCall{done: make(chan struct{})}
	d.wakes[id] = call
	d.wakeMu.Unlock()
	defer func() {
		d.wakeMu.Lock()
		delete(d.wakes, id)
		d.wakeMu.Unlock()
		close(call.done)
	}()
	call.err = d.wakeSessionOnce(ctx, id, token, autonomy)
	return call.err
}

func (d *Daemon) wakeSessionOnce(ctx context.Context, id, token string, autonomy bool) error {
	a, err := d.agentView(ctx, id)
	if err != nil {
		return err
	}
	switch a.Harness {
	case "claude":
		return d.wakeClaude(ctx, id, token, autonomy)
	case "codex", "opencode", "agy":
		if !autonomy {
			return errors.New("this session is woken only when its agent's autonomy is wake")
		}
		if err := d.wakeGuard(a); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, 110*time.Second)
		defer cancel()
		switch a.Harness {
		case "codex":
			return d.wakeCodex(ctx, a)
		case "agy":
			return d.wakeAgy(ctx, a)
		}
		return d.wakeOpenCode(ctx, a)
	}
	return fmt.Errorf("%s sessions cannot be woken", a.Harness)
}

// wakeGuard holds the checks every wake shares: a known, offline, local owner
// session in a folder that still exists.
func (d *Daemon) wakeGuard(a protocol.AgentView) error {
	if a.NodeID != d.cfg.NodeID || a.Worker != nil || a.NativeID == "" || a.Online {
		return fmt.Errorf("not an offline local %s owner session", a.Harness)
	}
	if d.workerBySession(a.SessionID) != nil {
		return errors.New("workers cannot be woken")
	}
	if _, ok, err := d.st.workerBySession(a.SessionID); err != nil || ok {
		if err != nil {
			return err
		}
		return errors.New("workers cannot be woken")
	}
	info, err := os.Stat(a.Cwd)
	if err != nil || !info.IsDir() {
		return errors.New("session folder is gone")
	}
	return nil
}

// wakeCodex reopens the saved thread on the shared app server with
// thread/resume, in the session's folder. Codex then lists it as loaded, the
// daemon registers it, and the gateway delivers the queued messages with
// thread/queue/add. No turn starts here and no window opens.
func (d *Daemon) wakeCodex(ctx context.Context, a protocol.AgentView) error {
	r := protocol.StartedSession{ID: protocol.NewID("wake"), Status: "starting", NodeID: d.cfg.NodeID, Hostname: d.hostName(), Harness: "codex", Path: a.Cwd, NativeID: a.NativeID, Type: d.resumedRole(ctx, a)}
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
	if home, def := d.cfg.CodexHome, defaultCodexHome(); home != "" && home != def {
		cmd.Env = workerEnv(os.Environ(), map[string]string{"CODEX_HOME": home})
	}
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

// wakeOpenCode loads the saved session in the owner's OpenCode service, in the
// session's folder, so the plugin registers it again. It never creates a
// session and never opens a viewer.
func (d *Daemon) wakeOpenCode(ctx context.Context, a protocol.AgentView) error {
	service, err := d.ownerOpenCodeService()
	if err != nil {
		return fmt.Errorf("the OpenCode service is not running on %s", d.cfg.Hostname)
	}
	routes, err := d.discoverOpenCodeRoutes(ctx, service.URL, service.Password, "", service.identity)
	if err != nil {
		return fmt.Errorf("cannot reach the OpenCode service: %w", err)
	}
	api := openCodeWorkerAPI(ctx, service.URL, service.Password)
	directory := strings.ReplaceAll(url.QueryEscape(a.Cwd), "+", "%20")
	role := d.resumedRole(ctx, a)
	for _, step := range []struct {
		op opencodeapi.Operation
		id string
	}{{opencodeapi.GetSession, a.NativeID}, {opencodeapi.Location, ""}} {
		path, err := routes.Path(step.op, step.id)
		if err != nil {
			return err
		}
		body, code, err := api(step.op.Method(), path, nil, "x-opencode-directory", directory)
		if err != nil {
			return errors.New("cannot reach the OpenCode service")
		}
		if code != http.StatusOK {
			return fmt.Errorf("OpenCode refused to load the session (HTTP %d)", code)
		}
		if step.op == opencodeapi.GetSession && role != "" {
			if err := ensureOpenCodeUnattendedPermissions(api, routes, a.NativeID, directory, body); err != nil {
				return err
			}
		}
	}
	return d.waitWokenSession(ctx, "opencode", a)
}

// wakeAgy resumes the conversation as a session resume does. agy has no server
// or background mode, so it runs in a pane of agent-net's herdr, never the
// owner's (decision 0154). A conversation that a live process holds is never
// started a second time, even when the gateway shows it offline.
func (d *Daemon) wakeAgy(ctx context.Context, a protocol.AgentView) error {
	// A recorded live process means "offline" is wrong, whatever its command
	// line says: register it again, and messages are typed into it as usual.
	pid, err := d.agyRecordedLive(a.NativeID)
	if err != nil {
		return err
	}
	if pid != 0 {
		if ad, ok := d.adapters["agy"].(*agyAdapter); ok {
			ad.wake()
		}
		if err := d.waitWokenSession(ctx, "agy", a); err != nil {
			return fmt.Errorf("agy process %d runs this conversation, so no second one is started: %w", pid, err)
		}
		return nil
	}
	// The command line names the conversation. Its folder is not compared:
	// reading it can time out on a loaded Mac, which would start a second copy.
	if slices.ContainsFunc(processList(), func(pid int) bool {
		return agyProcess(pid) && agyArgsConversation(processArgs(pid), a.NativeID)
	}) {
		return errors.New("an agy process already runs this conversation")
	}
	if _, err := d.launchOwnerAgy(d.resumeRecord(a), startFirstMessage{}, a.NativeID, "", "", false, d.agyTrusted(a.NativeID)); err != nil {
		return err
	}
	return d.waitWokenSession(ctx, "agy", a)
}

// agyRecordedLive is the live agy process that the daemon's record names for
// the conversation, or 0. A record that only the state database still has is
// put back in memory.
func (d *Daemon) agyRecordedLive(native string) (int, error) {
	d.mu.Lock()
	e := d.agyEvents[native]
	d.mu.Unlock()
	if e.Started && agyMainLive(e.PID, e.ProcessStart) {
		return e.PID, nil
	}
	rows, err := d.st.agyMains()
	if err != nil {
		return 0, err
	}
	for _, r := range rows {
		if r.ConversationID == native && agyMainLive(r.PID, r.ProcessStart) {
			d.mu.Lock()
			if d.agyEvents == nil {
				d.agyEvents = make(map[string]antigravityEvent)
			}
			d.agyEvents[native] = r.event()
			d.mu.Unlock()
			return r.PID, nil
		}
	}
	return 0, nil
}

// waitWokenSession waits until discovery has registered the resumed session
// under the same gateway session ID.
func (d *Daemon) waitWokenSession(ctx context.Context, harness string, a protocol.AgentView) error {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if d.SessionID(harness, a.NativeID) == a.SessionID {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the resumed %s session did not register: %w", harness, ctx.Err())
		case <-ticker.C:
		}
	}
}

// attachWait bounds how long attachLive waits for the gateway to show the
// session online after the registration.
const attachWait = 15 * time.Second

// attachLive brings a session this daemon holds live, and the gateway shows
// offline, online at the gateway. It starts nothing. An OpenCode conversation
// lives in the owner's shared service, so it stays loaded after the owner
// closes it in agent-net (session_stop), and its plugin stays connected. The
// gateway keeps a closed session offline and ignores its registration until
// OpenCode reports newer activity (UpsertSession), so a wake that answered
// "already live" left the queued messages to expire. Here the close is lifted
// the way Enter lifts it, and the session is registered with force. It fails,
// with the reason, when the gateway still shows the session offline.
func (d *Daemon) attachLive(ctx context.Context, a protocol.AgentView, ls *localSession) error {
	id := a.SessionID
	if ls.info.Harness == "opencode" && ls.info.Worker == nil {
		// A role session must keep its unattended permission whenever it is
		// brought back, as on every other resume path.
		if err := d.ensureLiveOpenCodeRole(ctx, a, ls); err != nil {
			return err
		}
		if _, err := d.call(ctx, "session.remove", protocol.SessionRemove{SessionID: id, Reopen: true}); err != nil {
			return fmt.Errorf("cannot reopen the session at the gateway: %w", err)
		}
		d.liftOpenCodeStop("opencode", ls.info.NativeID)
	}
	d.pushSession(ls)
	ctx, cancel := context.WithTimeout(ctx, attachWait)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if a, err := d.agentView(ctx, id); err == nil && a.Online {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("the session is running here, but the gateway still shows it offline after it was registered again")
		case <-ticker.C:
		}
	}
}

// ensureLiveOpenCodeRole runs the same permission read and patch as a wake or
// resume does, for a role session the shared service already holds. An
// ordinary session has nothing to check.
func (d *Daemon) ensureLiveOpenCodeRole(ctx context.Context, a protocol.AgentView, ls *localSession) error {
	if d.resumedRole(ctx, a) == "" {
		return nil
	}
	nativeID, cwd := firstNonEmpty(a.NativeID, ls.info.NativeID), firstNonEmpty(a.Cwd, ls.info.Cwd)
	service, err := d.ownerOpenCodeService()
	if err != nil {
		return fmt.Errorf("the OpenCode service is not running on %s", d.cfg.Hostname)
	}
	routes, err := d.discoverOpenCodeRoutes(ctx, service.URL, service.Password, "", service.identity)
	if err != nil {
		return fmt.Errorf("cannot reach the OpenCode service: %w", err)
	}
	api := openCodeWorkerAPI(ctx, service.URL, service.Password)
	directory := strings.ReplaceAll(url.QueryEscape(cwd), "+", "%20")
	path, err := routes.Path(opencodeapi.GetSession, nativeID)
	if err != nil {
		return err
	}
	body, code, err := api(opencodeapi.GetSession.Method(), path, nil, "x-opencode-directory", directory)
	if err != nil {
		return errors.New("cannot reach the OpenCode service")
	}
	if code != http.StatusOK {
		return fmt.Errorf("OpenCode refused to load the session (HTTP %d)", code)
	}
	return ensureOpenCodeUnattendedPermissions(api, routes, nativeID, directory, body)
}
