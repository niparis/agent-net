package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/niparis/agent-net/internal/claudetrust"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

// Composable role sessions (decision 0203). Every managed role declares a
// roleSpec and shares this lifecycle engine on top of sessionStart, without
// role-specific branches inside the engine.

const (
	defaultRoleLoopEvery  = time.Minute
	defaultRoleStartRetry = 10 * time.Minute
)

// roleStatus is the current gateway state of a role session.
type roleStatus struct {
	SessionID string
	Online    bool
	Cleared   bool
}

// roleSpec describes a composable managed role session. Roles differ only in
// their MCP access profile, initial prompt, skills, folder, model list, status
// check and gateway pin.
type roleSpec struct {
	Name         string
	ErrorLabel   string
	LogPrefix    string
	MCPProfile   toolcatalog.Role
	Folder       func() string
	FirstMessage string
	Skills       []string
	LoopEvery    time.Duration
	RetryAfter   time.Duration
	ShouldRun    func() bool
	Starting     *atomic.Bool
	Status       func(context.Context) (roleStatus, error)
	// Pick chooses the harness and model for a start. When nil, the engine
	// asks the gateway's 0162 gate via pickRoleOnMachine for spec.Name.
	Pick func(context.Context) (protocol.RolePickResult, error)
	// ConfigureStart lets a role set extra SessionStartRequest fields before
	// launch (for example Chief: true during 2C.1).
	ConfigureStart func(*protocol.SessionStartRequest, protocol.RolePickResult)
	Pin            func(ctx context.Context, sessionID string) error
}

func (s roleSpec) logPrefix() string {
	if s.LogPrefix != "" {
		return s.LogPrefix
	}
	return s.Name
}

func (s roleSpec) errorLabel() string {
	if s.ErrorLabel != "" {
		return s.ErrorLabel
	}
	return "the " + s.Name
}

type roleLoopState struct {
	failedAt time.Time
}

func (s *roleLoopState) step(ctx context.Context, d *Daemon, spec roleSpec, now time.Time) {
	if spec.ShouldRun != nil && !spec.ShouldRun() {
		return
	}
	retry := spec.RetryAfter
	if retry <= 0 {
		retry = defaultRoleStartRetry
	}
	if !s.failedAt.IsZero() && now.Sub(s.failedAt) < retry {
		return
	}
	s.failedAt = time.Time{}
	if err := d.ensureRoleSession(ctx, spec); err != nil {
		s.failedAt = now
		d.Logf("%s.start failed: %v", spec.logPrefix(), err)
	}
}

// runRoleLoop keeps a managed role session running by checking on spec's
// cadence and backing off after a failed start.
func (d *Daemon) runRoleLoop(ctx context.Context, spec roleSpec) {
	every := spec.LoopEvery
	if every <= 0 {
		every = defaultRoleLoopEvery
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	var state roleLoopState
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		state.step(ctx, d, spec, time.Now())
	}
}

// ensureRoleSession starts the role described by spec when no session is
// pinned, or when the pinned session is offline on a harness that cannot be
// woken. An online session, a cleared role, or an offline session on a
// wakeable harness is left alone.
func (d *Daemon) ensureRoleSession(ctx context.Context, spec roleSpec) error {
	if spec.Starting != nil {
		if !spec.Starting.CompareAndSwap(false, true) {
			return nil
		}
		defer spec.Starting.Store(false)
	}
	if spec.Status == nil {
		return fmt.Errorf("%s status check is not configured", spec.Name)
	}
	st, err := spec.Status(ctx)
	if err != nil {
		return err
	}
	if st.SessionID == "" && st.Cleared {
		return nil
	}
	if st.SessionID != "" {
		if st.Online {
			return nil
		}
		if a, err := d.agentView(ctx, st.SessionID); err == nil && protocol.WakeHarness(a.Harness) {
			return nil
		}
	}
	pick, err := d.pickRoleForSpec(ctx, spec)
	if err != nil {
		return fmt.Errorf("%s model: %w", spec.Name, err)
	}
	dir := ""
	if spec.Folder != nil {
		dir = spec.Folder()
	}
	if dir != "" {
		if _, err := os.Stat(dir); err == nil && pick.Harness == "claude" {
			// A folder agent-net made before is trusted for Claude only when
			// an earlier run used Claude. Trusting it again is safe: it is ours.
			if err := claudetrust.Set(dir); err != nil {
				return fmt.Errorf("trust %s folder: %w", spec.errorLabel(), err)
			}
		}
	}
	req := protocol.SessionStartRequest{
		Path:         dir,
		Create:       true,
		NodeID:       d.cfg.NodeID,
		Harness:      pick.Harness,
		Model:        pick.Model,
		FirstMessage: spec.FirstMessage,
	}
	if spec.ConfigureStart != nil {
		spec.ConfigureStart(&req, pick)
	}
	started, err := d.sessionStart(ctx, req)
	if err != nil {
		return err
	}
	if started, err = d.waitRoleStarted(ctx, spec.errorLabel(), started); err != nil {
		return err
	}
	if spec.Pin != nil {
		if err := spec.Pin(ctx, started.SessionID); err != nil {
			return fmt.Errorf("pin %s: %w", spec.errorLabel(), err)
		}
	}
	d.Logf("%s.start harness=%s model=%s session=%s", spec.logPrefix(), pick.Harness, pick.Model, started.SessionID)
	return nil
}

func (d *Daemon) pickRoleForSpec(ctx context.Context, spec roleSpec) (protocol.RolePickResult, error) {
	if spec.Pick != nil {
		return spec.Pick(ctx)
	}
	return d.pickRoleOnMachine(ctx, spec.Name, d.cfg.NodeID, nil, protocol.RoleModel{}, false)
}

// waitRoleStarted follows a local role start until it has a session ID or has failed.
func (d *Daemon) waitRoleStarted(ctx context.Context, label string, r protocol.StartedSession) (protocol.StartedSession, error) {
	ctx, cancel := context.WithTimeout(ctx, d.workerSettings("").StartTimeout)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		switch {
		case r.Status == "failed":
			return r, errors.New(label + " did not start: " + r.Error)
		case r.Status == "needs_trust" || r.Status == "needs_create":
			return r, errors.New(label + " did not start: " + r.Status)
		case r.Status == "started" && r.SessionID != "":
			return r, nil
		}
		select {
		case <-ctx.Done():
			return r, fmt.Errorf("%s did not register: %w", label, ctx.Err())
		case <-ticker.C:
		}
		next, err := d.sessionStartGetLocal(r.ID)
		if err != nil {
			return r, err
		}
		r = next
	}
}
