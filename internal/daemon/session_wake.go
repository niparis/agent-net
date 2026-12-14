package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// wakeCall is one session wake in flight. Later wakes of the same session
// wait for it and share its result.
type wakeCall struct {
	done chan struct{}
	err  error
}

// wakeSession resumes an offline owner session so queued messages can be
// delivered. Claude keeps its own rules (wakeClaude). Codex, OpenCode and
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
	waker, ok := d.sessionHarness(a.Harness).(sessionWaker)
	if !ok {
		return fmt.Errorf("%s sessions cannot be woken", a.Harness)
	}
	return waker.wake(ctx, d, a, token, autonomy)
}

// runAutonomyWake runs the wake of a harness that is woken only for an agent
// whose autonomy is wake.
func (d *Daemon) runAutonomyWake(ctx context.Context, a protocol.AgentView, autonomy bool, wake func(context.Context, protocol.AgentView) error) error {
	if !autonomy {
		return errors.New("this session is woken only when its agent's autonomy is wake")
	}
	if err := d.wakeGuard(a); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 110*time.Second)
	defer cancel()
	return wake(ctx, a)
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
	if preparer, ok := d.sessionHarness(ls.info.Harness).(sessionAttachPreparer); ok && ls.info.Worker == nil {
		if err := preparer.beforeAttachLive(ctx, d, a, ls); err != nil {
			return err
		}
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

func (d *Daemon) onSessionWakeFrame(ctx context.Context, l *link, h protocol.Header, raw []byte) {
	var p struct {
		SessionID string `json:"session_id"`
		Token     string `json:"token"`
		Autonomy  string `json:"autonomy"`
	}
	var err error
	if json.Unmarshal(raw, &p) != nil || p.SessionID == "" {
		err = errors.New("bad session wake")
	} else {
		err = d.wakeSession(ctx, p.SessionID, p.Token, p.Autonomy == protocol.AutonomyWake)
	}
	if res, e := protocol.EncodeResult(h.ID, map[string]bool{"ok": err == nil}, err); e == nil {
		l.write(ctx, res)
	}
}
