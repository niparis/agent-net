package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/niparis/agent-net/internal/daemon/opencodeapi"
	"github.com/niparis/agent-net/internal/protocol"
)

// sessionStop is owner-gated by dispatchOperator. Terminal sessions are ended
// through herdr or by signalling only their registered harness process.
// A session on another machine is relayed through the gateway.
func (d *Daemon) sessionStop(ctx context.Context, id string) (protocol.SessionStopResult, error) {
	no := func(err error) (protocol.SessionStopResult, error) { return protocol.SessionStopResult{}, err }
	if d.sessionByID(id) == nil {
		a, err := d.agentView(ctx, id)
		if err != nil {
			return no(errors.New("session is not known on this machine or through the gateway"))
		}
		if a.NodeID != "" && a.NodeID != d.cfg.NodeID {
			return d.relaySessionStop(ctx, a.NodeID, id)
		}
	}
	return d.sessionStopLocal(ctx, id)
}

// relaySessionStop asks the gateway to stop a session on another machine.
func (d *Daemon) relaySessionStop(ctx context.Context, nodeID, id string) (protocol.SessionStopResult, error) {
	owner := d.ownerSessionID()
	if owner == "" {
		return protocol.SessionStopResult{}, errors.New("the owner session is not registered yet (is the gateway reachable?)")
	}
	data, err := d.call(ctx, protocol.FrameSessionStop, protocol.SessionRelay{Owner: owner, NodeID: nodeID, SessionID: id})
	if err != nil {
		return protocol.SessionStopResult{}, err
	}
	var res protocol.SessionStopResult
	if err := json.Unmarshal(data, &res); err != nil {
		return protocol.SessionStopResult{}, err
	}
	return res, nil
}

// sessionStopLocal stops a session on this machine. It is also the gateway's
// path, so it refuses a session that is not here instead of relaying again.
// Every stop that reaches it is the owner's or the CTO's, so after the stop it
// tells the gateway, which then never wakes the session for a message until
// it is started again.
func (d *Daemon) sessionStopLocal(ctx context.Context, id string) (protocol.SessionStopResult, error) {
	if id != "" && id == d.ctoSessionID() {
		if err := refuseCTOSelfControl(ctx); err != nil {
			return protocol.SessionStopResult{}, err
		}
		// The CTO keeps its own stop flag (setCTOStoppedByOwner), and the
		// daemon, not the gateway, starts it for a message.
		return d.stopCTOSession(ctx)
	}
	d.recordTestRunOwners()
	res, err := d.stopLocalHarness(ctx, id)
	if err != nil {
		return res, err
	}
	// A suite the session started runs in a process group of its own, so the
	// stop of the harness leaves it running. A refused stop ends nothing.
	d.endTestRunsOf(ctx, id)
	// The stop holds daemon locks, so the gateway is told after it returns.
	// An older gateway does not know the frame: the stop itself still stands.
	if _, merr := d.call(ctx, protocol.FrameSessionStopped, protocol.SessionRemove{SessionID: id}); merr != nil {
		d.Logf("session.stop: the gateway did not record the stop of %s: %v", id, merr)
	}
	return res, nil
}

// stopLocalHarness ends the harness of a session on this machine.
func (d *Daemon) stopLocalHarness(ctx context.Context, id string) (protocol.SessionStopResult, error) {
	no := func(err error) (protocol.SessionStopResult, error) { return protocol.SessionStopResult{}, err }
	ls := d.sessionByID(id)
	if ls == nil {
		return no(errors.New("session is not known on this machine"))
	}
	info := d.infoOf(ls)
	if info.Worker != nil {
		return no(errors.New("use worker_stop for a worker"))
	}
	name := ""
	if view, err := d.agentView(ctx, id); err == nil && view.Profile.Name != "" {
		name = cleanLine(view.Profile.Name)
	}
	if name == "" {
		name = cleanLine(firstNonEmpty(info.Name, info.Repo.Project))
	}
	if name == "" && strings.TrimSpace(info.Cwd) != "" && filepath.Clean(info.Cwd) != "/" && filepath.Clean(info.Cwd) != "." {
		name = cleanLine(filepath.Base(filepath.Clean(info.Cwd)))
	}
	if name == "" {
		name = cleanLine(info.NativeID)
	}
	result := protocol.SessionStopResult{Note: "Stopped " + name + ". The conversation is kept."}
	terminalStop := func() (protocol.SessionStopResult, error) {
		if _, err := d.stopTerminalSession(ctx, ls, info); err != nil {
			return no(err)
		}
		if info.Harness == "codex" {
			d.releaseOwnerCodex(info.NativeID)
		}
		return result, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	switch info.Harness {
	case "codex":
		// A refresh can drop a thread's row while its session is still known.
		// Discovery also recorded where the thread runs, so that record decides
		// too, and a shared thread never falls to the terminal lookup.
		if a, ok := d.adapters["codex"].(*codexAdapter); ok && (a.isThread(info.NativeID) || info.Delivery == codexAppServerDelivery) {
			d.markOwnerStop(ls, true)
			if err := a.archive(ctx, info.NativeID); err != nil {
				d.markOwnerStop(ls, false)
				return no(fmt.Errorf("Codex could not stop %s: %w", name, err))
			}
			d.releaseOwnerCodex(info.NativeID)
			result.Note = "Stopped " + name + ". The conversation is archived in Codex."
			return result, nil
		}
		if info.Mode == protocol.ModeForeground || info.Status == "busy" {
			return terminalStop()
		}
		if d.releaseOwnerCodex(info.NativeID) {
			d.markOwnerStop(ls, true)
			return result, nil
		}
		return terminalStop()
	case "claude":
		// Serialize an explicit stop with automatic wake validation and launch.
		d.claudeStartMu.Lock()
		defer d.claudeStartMu.Unlock()
		p, ok := d.adapters["claude"].(EnterRefProvider)
		if !ok {
			return terminalStop()
		}
		kind, job := p.EnterRef(info.NativeID)
		if kind != "bg" {
			return terminalStop()
		}
		if job == "" && len(info.NativeID) >= 8 {
			job = info.NativeID[:8]
		}
		if job == "" || strings.HasPrefix(job, "-") {
			return no(errors.New("Claude background job ID is missing or invalid"))
		}
		bin, err := d.harnessBinary("claude")
		if err != nil {
			return no(err)
		}
		d.markOwnerStop(ls, true)
		d.afterClaudeStop(job)
		if err := exec.CommandContext(ctx, bin, "stop", job).Run(); err != nil {
			d.markOwnerStop(ls, false)
			return no(fmt.Errorf("Claude could not stop %s: %w", name, err))
		}
	case "opencode":
		if info.Mode == protocol.ModeForeground {
			return terminalStop()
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
			return no(err)
		}
		result.Note = "Closed " + name + ". The conversation is kept; press v to see ended sessions and Enter to reopen it."
	case "pi":
		h, found := findHerdrPane(info.PID)
		fromServer := false
		if !found {
			h, found = findHerdrServer(info.PID)
			fromServer = found
		}
		if !found {
			return terminalStop()
		}
		bin := d.herdrBinary(h.bin)
		if bin == "" {
			return terminalStop()
		}
		var panes []herdrPaneInfo
		if fromServer {
			var err error
			panes, h.socket, err = d.herdrPanesFromServer(bin, h)
			if err != nil {
				return terminalStop()
			}
		} else {
			var err error
			panes, err = d.herdrPanes(bin, h.socket)
			if err != nil {
				return terminalStop()
			}
		}
		// A pane of the owner's own herdr is read-only (decision 0154): the
		// process is signalled instead.
		if !d.isAgentNetHerdr(bin, h.socket) {
			return terminalStop()
		}
		for _, pane := range panes {
			if herdrIDRe.MatchString(pane.PaneID) && d.herdrHolds(bin, h.socket, pane.PaneID, pidChain(info.PID)) {
				d.markOwnerStop(ls, true)
				if _, err := d.herdrRun(bin, h.socket, "pane", "close", pane.PaneID); err != nil {
					d.markOwnerStop(ls, false)
					return no(fmt.Errorf("herdr could not stop %s: %w", name, err))
				}
				return result, nil
			}
		}
		return terminalStop()
	default:
		return terminalStop()
	}
	return result, nil
}

// Mark the request before the harness exits, so discovery does not mistake an
// owner stop for an unexpected disappearance.
func (d *Daemon) markOwnerStop(ls *localSession, stopped bool) {
	d.mu.Lock()
	ls.ownerStopped = stopped
	d.mu.Unlock()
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

// stopSessionProcess never signals a parent shell or a process that replaced
// the registered harness. Recheck identity before escalation as well.
func stopSessionProcess(ctx context.Context, pid int, token string, grace time.Duration) error {
	return stopProcess(ctx, pid, token, grace, false)
}

// stopProcess sends SIGTERM to the process that pid and token name, and SIGKILL
// if it outlives grace. With groupIfLeader, a process that leads its group is
// signalled with its group. Any other is signalled alone, so a parent shell
// never is.
func stopProcess(ctx context.Context, pid int, token string, grace time.Duration, groupIfLeader bool) error {
	matches := func() bool { now, live := procToken(pid); return pid > 1 && token != "" && live && now == token }
	if !matches() {
		return errors.New("session process no longer matches its registered process")
	}
	signal := func(sig syscall.Signal) error {
		if groupIfLeader {
			if pgid, err := syscall.Getpgid(pid); err == nil && pgid == pid {
				return syscall.Kill(-pid, sig)
			}
		}
		return syscall.Kill(pid, sig)
	}
	if err := signal(syscall.SIGTERM); err != nil {
		return err
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		if !matches() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		case <-timer.C:
			if matches() {
				return signal(syscall.SIGKILL)
			}
			return nil
		}
	}
}

// stopTerminalSession ends the program of a session that runs in a terminal:
// it closes the herdr pane that holds it, or signals only the registered
// process. It returns the process ID, so a caller that must start the session
// again can wait for the process to be gone.
func (d *Daemon) stopTerminalSession(ctx context.Context, ls *localSession, info protocol.SessionInfo) (int, error) {
	pid, token, err := d.stopTarget(ls, info)
	if err != nil {
		return 0, err
	}
	d.markOwnerStop(ls, true)
	fail := func(err error) (int, error) { d.markOwnerStop(ls, false); return 0, err }
	if h, found := findHerdrPane(pid); found {
		if bin := d.herdrBinary(h.bin); bin != "" && d.isAgentNetHerdr(bin, h.socket) {
			panes, err := d.herdrPanes(bin, h.socket)
			if err != nil {
				return fail(err)
			}
			for _, pane := range panes {
				if herdrIDRe.MatchString(pane.PaneID) && d.herdrHolds(bin, h.socket, pane.PaneID, pidChain(pid)) {
					if _, err := d.herdrRun(bin, h.socket, "pane", "close", pane.PaneID); err != nil {
						return fail(err)
					}
					return pid, nil
				}
			}
		}
	}
	if err := stopSessionProcess(ctx, pid, token, 5*time.Second); err != nil {
		return fail(err)
	}
	return pid, nil
}
