package daemon

import (
	"context"
	"fmt"

	"github.com/niparis/agent-net/internal/protocol"
)

type piSessionHarness struct{}

func (piSessionHarness) start(ctx context.Context, d *Daemon, in sessionStartInput) (protocol.StartedSession, error) {
	if err := d.reservePendingStartAgent(ctx, in.r); err != nil {
		return protocol.StartedSession{}, err
	}
	return d.launchOwnerPi(in.r, in.first, "", in.p.HerdrSocket, in.p.HerdrPaneID, in.notify)
}

func (piSessionHarness) resume(_ context.Context, d *Daemon, in sessionResumeInput) (protocol.StartedSession, error) {
	return d.launchOwnerPi(in.r, startFirstMessage{}, in.a.NativeID, in.socket, in.pane, false)
}

func (d *Daemon) launchOwnerPi(r protocol.StartedSession, first startFirstMessage, resume, socket, pane string, notify bool) (protocol.StartedSession, error) {
	bin, err := d.harnessBinary("pi")
	if err != nil {
		return protocol.StartedSession{}, err
	}
	var piArgs []string
	if resume == "" {
		native, err := newUUID()
		if err != nil {
			return protocol.StartedSession{}, err
		}
		if r.AgentID != "" {
			if err := d.reserveStartAgent(d.ctoCtx, "pi", native, r.AgentID, r.ID, r.Path, r.Project); err != nil {
				return protocol.StartedSession{}, err
			}
		}
		r.NativeID = native
		if err := d.bindRepoStart(d.ctoCtx, r); err != nil {
			return protocol.StartedSession{}, err
		}
		piArgs = []string{bin, "--session-id", native, "--name", r.Project}
		if r.Model != "" {
			piArgs = append(piArgs, "--model", r.Model)
		}
	} else {
		r.NativeID = resume
		piArgs = []string{bin, "--session", resume}
	}
	// Pi 1.5 defaults to tuiMode fullscreen, which turns mouse capture on and
	// stops the terminal's own text selection, so copy-paste fails. Regular mode
	// leaves the mouse to the terminal. Claude sessions get the same choice
	// from the user's Claude settings (decision 0128); Pi has no env var for it.
	piArgs = append(piArgs, "--tui-mode", "regular")
	timeout := d.workerSettings("").StartTimeout
	plan := protocol.EnterPlan{Argv: piArgs, Dir: r.Path, Host: r.Hostname, Env: map[string]string{"PATH": d.sessionSearchPATH()}}
	opened := d.viewPlan("pi:"+r.NativeID, r.Project, true, plan)
	if !opened.OpenedHerdr {
		return protocol.StartedSession{}, fmt.Errorf("cannot start Pi in herdr on %s: %s", d.hostName(), opened.Note)
	}
	r.EnterPlan = &opened
	d.recordStartedSession(r)
	// The launch belongs to the daemon, not the requesting socket.
	d.wg.Add(1)
	go func(r protocol.StartedSession) {
		defer d.wg.Done()
		cctx, cancel := context.WithTimeout(d.ctoCtx, timeout)
		defer cancel()
		var startErr error
		if r.SessionID, startErr = d.awaitSessionID(cctx, "pi", r.NativeID); startErr != nil {
			startErr = fmt.Errorf("the daemon did not register the Pi session: %w", startErr)
		}
		if startErr == nil {
			d.noteRequestedModel("pi", r.NativeID, r.Model)
			startErr = d.startRegistered(cctx, &r)
		}
		if startErr == nil {
			if startErr = d.sendFirstMessage(cctx, r.SessionID, first); startErr != nil {
				keepUnsentFirstMessage(&r, first)
			}
		}
		r.Status = "started"
		if startErr != nil {
			r.Status, r.Error = "failed", startErr.Error()
		}
		d.finishStartedSession(r, notify)
	}(r)
	return r, nil
}

func (piSessionHarness) stop(ctx context.Context, d *Daemon, in sessionStopInput) (protocol.SessionStopResult, error) {
	ls, info, name := in.ls, in.info, in.name
	h, found := findHerdrPane(info.PID)
	fromServer := false
	if !found {
		h, found = findHerdrServer(info.PID)
		fromServer = found
	}
	if !found {
		return d.stopTerminalResult(ctx, in)
	}
	bin := d.paneHerdr(h)
	if bin == "" {
		return d.stopTerminalResult(ctx, in)
	}
	var panes []herdrPaneInfo
	if fromServer {
		var err error
		panes, h.socket, err = d.herdrPanesFromServer(bin, h)
		if err != nil {
			return d.stopTerminalResult(ctx, in)
		}
	} else {
		var err error
		panes, err = d.herdrPanes(bin, h.socket)
		if err != nil {
			return d.stopTerminalResult(ctx, in)
		}
	}
	// A pane of the owner's own herdr is read-only (decision 0154): the
	// process is signalled instead.
	if !d.isAgentNetHerdr(bin, h.socket) {
		return d.stopTerminalResult(ctx, in)
	}
	for _, pane := range panes {
		if herdrIDRe.MatchString(pane.PaneID) && d.herdrHolds(bin, h.socket, pane.PaneID, pidChain(info.PID)) {
			d.markOwnerStop(ls, true)
			if _, err := d.herdrRun(bin, h.socket, "pane", "close", pane.PaneID); err != nil {
				d.markOwnerStop(ls, false)
				return protocol.SessionStopResult{}, fmt.Errorf("herdr could not stop %s: %w", name, err)
			}
			return in.result, nil
		}
	}
	return d.stopTerminalResult(ctx, in)
}

func (piSessionHarness) compactContext(_ context.Context, _ *Daemon, t autoCompactTarget) (int64, int64, string, bool, bool) {
	if t.contextTokens <= 0 || t.contextLimit <= 0 {
		return 0, 0, t.model, false, true
	}
	return t.contextTokens, t.contextLimit, t.model, t.status == "busy", true
}

// pi compacts over the session's own connection. Its compaction is not kept in
// the session history here, so the idle guard does not record it.
func (piSessionHarness) compact(_ context.Context, _ *Daemon, t autoCompactTarget, reason string) (bool, error) {
	if t.conn == nil {
		return false, fmt.Errorf("pi session is not connected")
	}
	return false, t.conn.writeJSON(map[string]any{"method": "compact", "params": map[string]any{"reason": reason}})
}
