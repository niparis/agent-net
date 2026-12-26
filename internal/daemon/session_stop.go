package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"syscall"
	"time"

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
	return decodeReply[protocol.SessionStopResult](d.call(ctx, protocol.FrameSessionStop, protocol.SessionRelay{Owner: owner, NodeID: nodeID, SessionID: id}))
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
	d.recordTestRunOwners(ctx)
	res, err := d.stopLocalHarness(ctx, id)
	if err != nil {
		return res, err
	}
	d.recordSessionEnd(id)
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
	in := sessionStopInput{ls: ls, info: info, id: id, name: name,
		result: protocol.SessionStopResult{Note: "Stopped " + name + ". The conversation is kept."}}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var res protocol.SessionStopResult
	var err error
	if stopper, ok := d.sessionHarness(info.Harness).(sessionStopper); ok {
		res, err = stopper.stop(ctx, d, in)
	} else {
		res, err = d.stopTerminalResult(ctx, in)
	}
	if err != nil {
		return res, err
	}
	panes := d.closeHostedHerdrPane(info.Harness, id, info.NativeID)
	d.Logf("%s.stop session=%s native=%s panes=%d", firstNonEmpty(info.Harness, "session"), id, info.NativeID, panes)
	return res, nil
}

// closeHostedHerdrPane closes any pane agent-net hosts for the session.
// Panes in the owner's own herdr are never touched (decision 0154).
func (d *Daemon) closeHostedHerdrPane(harness, sessionID, nativeID string) int {
	keys := make([]string, 0, 2)
	if sessionID != "" {
		keys = append(keys, sessionID)
	}
	if harness != "" && nativeID != "" {
		keys = append(keys, harness+":"+nativeID)
	}
	// Fresh agy starts record their hosted pane under "agy:"+startID rather
	// than the conversation ID (session_harness_agy.go).
	if harness == "agy" && sessionID != "" {
		d.mu.Lock()
		for startID, r := range d.startedSessions {
			if r.SessionID == sessionID && r.Harness == "agy" && startID != "" {
				keys = append(keys, "agy:"+startID)
			}
		}
		d.mu.Unlock()
	}
	type paneRef struct{ bin, socket, pane string }
	seenKeys := make(map[string]bool, len(keys))
	seenPanes := make(map[paneRef]bool, len(keys))
	prefix := firstNonEmpty(harness, "session")
	closed := 0
	for _, viewKey := range keys {
		if viewKey == "" || seenKeys[viewKey] {
			continue
		}
		seenKeys[viewKey] = true
		d.herdrOpenMu.Lock()
		old, ok := d.herdrOpened[viewKey]
		if ok {
			delete(d.herdrOpened, viewKey)
		}
		d.herdrOpenMu.Unlock()
		if !ok || old.bin == "" || old.pane == "" || !d.isAgentNetHerdr(old.bin, old.socket) {
			continue
		}
		ref := paneRef{bin: old.bin, socket: old.socket, pane: old.pane}
		if seenPanes[ref] {
			continue
		}
		seenPanes[ref] = true
		if _, err := d.herdrRun(old.bin, old.socket, "pane", "close", old.pane); err != nil {
			d.Logf("%s.stop: could not close hosted pane %s for %s: %v", prefix, old.pane, sessionID, err)
			continue
		}
		closed++
	}
	return closed
}

// forgetClosedHerdrPane removes any record of a hosted pane that a harness or
// terminal stop already closed, so the common stop path does not close it twice.
func (d *Daemon) forgetClosedHerdrPane(bin, socket, pane string) {
	if pane == "" {
		return
	}
	d.herdrOpenMu.Lock()
	defer d.herdrOpenMu.Unlock()
	for k, p := range d.herdrOpened {
		if p.bin == bin && p.socket == socket && p.pane == pane {
			delete(d.herdrOpened, k)
		}
	}
}

// stopTerminalResult stops a session through the terminal that holds it.
func (d *Daemon) stopTerminalResult(ctx context.Context, in sessionStopInput) (protocol.SessionStopResult, error) {
	if _, err := d.stopTerminalSession(ctx, in.ls, in.info); err != nil {
		return protocol.SessionStopResult{}, err
	}
	return in.result, nil
}

// Mark the request before the harness exits, so discovery does not mistake an
// owner stop for an unexpected disappearance.
func (d *Daemon) markOwnerStop(ls *localSession, stopped bool) {
	d.mu.Lock()
	ls.ownerStopped = stopped
	d.mu.Unlock()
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
		if bin := d.paneHerdr(h); bin != "" && d.isAgentNetHerdr(bin, h.socket) {
			panes, err := d.herdrPanes(bin, h.socket)
			if err != nil {
				return fail(err)
			}
			for _, pane := range panes {
				if herdrIDRe.MatchString(pane.PaneID) && d.herdrHolds(bin, h.socket, pane.PaneID, pidChain(pid)) {
					if _, err := d.herdrRun(bin, h.socket, "pane", "close", pane.PaneID); err != nil {
						return fail(err)
					}
					d.forgetClosedHerdrPane(bin, h.socket, pane.PaneID)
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
