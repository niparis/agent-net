package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/niparis/agent-net/internal/claudetrust"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

// localRoleLaunchKey marks a context created by the local daemon's managed role
// engine (role_session.go). Only calls carrying this marker may attach the
// privileged CTO MCP profile; untrusted socket, peer or relayed callers cannot.
type localRoleLaunchKey struct{}

func withLocalRoleLaunch(ctx context.Context) context.Context {
	return context.WithValue(ctx, localRoleLaunchKey{}, true)
}

func isLocalRoleLaunch(ctx context.Context) bool {
	ok, _ := ctx.Value(localRoleLaunchKey{}).(bool)
	return ok
}

// localOnlyStartOption names the first session_start option that only local
// daemon role launches may set, or "" when the request sets none of them.
func localOnlyStartOption(p protocol.SessionStartRequest) string {
	switch {
	case p.MCPProfile == string(toolcatalog.RoleCTO):
		return "mcp_profile cto"
	case p.FullPower:
		return "full_power"
	case len(p.RoleSkills) > 0:
		return "role_skills"
	case p.InitialPrompt != "":
		return "initial_prompt"
	}
	return ""
}

// validateRoleStartOptions enforces the local-only role option boundary at the
// session_start entry points: mcp_profile cto, full_power, role_skills and
// initial_prompt are refused for socket, peer and relayed callers.
func validateRoleStartOptions(ctx context.Context, p protocol.SessionStartRequest) error {
	switch p.MCPProfile {
	case "", string(toolcatalog.RoleAgent), string(toolcatalog.RoleCTO):
	default:
		return fmt.Errorf("unknown mcp_profile %q", p.MCPProfile)
	}
	if option := localOnlyStartOption(p); option != "" && !isLocalRoleLaunch(ctx) {
		return fmt.Errorf("%s is reserved for local daemon role launches", option)
	}
	return nil
}

// roleInstructionsBlock builds the composed system/developer instruction block
// from a role's InitialPrompt and RoleSkills. The prompt goes in as the role
// wrote it, so a role's launch carries exactly its own text.
func roleInstructionsBlock(initialPrompt string, skills []string) string {
	var parts []string
	if strings.TrimSpace(initialPrompt) != "" {
		parts = append(parts, initialPrompt)
	}
	var names []string
	for _, s := range skills {
		if s = strings.TrimSpace(s); s != "" {
			names = append(names, s)
		}
	}
	if len(names) > 0 {
		parts = append(parts, "Assigned role skills: "+strings.Join(names, ", "))
	}
	return strings.Join(parts, "\n\n")
}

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
	Name          string
	ErrorLabel    string
	LogPrefix     string
	MCPProfile    toolcatalog.Role
	AutoMemoryOff bool
	FullPower     bool
	Folder        func() string
	InitialPrompt string
	FirstMessage  string
	Skills        []string
	LoopEvery     time.Duration
	RetryAfter    time.Duration
	ShouldRun     func() bool
	Starting      *atomic.Bool
	Status        func(context.Context) (roleStatus, error)
	// Pick chooses the harness and model for a start. When nil, the engine
	// asks the gateway's 0162 gate via pickRoleOnMachine for spec.Name.
	Pick func(context.Context) (protocol.RolePickResult, error)
	// ConfigureStart lets a role set extra SessionStartRequest fields before
	// launch (the chief sets Chief: true so the gateway pins it as the chief).
	ConfigureStart func(*protocol.SessionStartRequest, protocol.RolePickResult)
	Pin            func(ctx context.Context, sessionID string) error
}

// claudeStartInput is the Claude launch options the role declares. The start
// path fills in the name, resume, model and first message.
func (s roleSpec) claudeStartInput() claudeStartInput {
	return claudeStartInput{
		MCPProfile:    s.MCPProfile,
		AutoMemoryOff: s.AutoMemoryOff,
		FullPower:     s.FullPower,
		InitialPrompt: s.InitialPrompt,
		RoleSkills:    s.Skills,
	}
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
		Path:          dir,
		Create:        true,
		NodeID:        d.cfg.NodeID,
		Harness:       pick.Harness,
		Model:         pick.Model,
		MCPProfile:    string(spec.MCPProfile),
		AutoMemoryOff: spec.AutoMemoryOff,
		FullPower:     spec.FullPower,
		InitialPrompt: spec.InitialPrompt,
		RoleSkills:    spec.Skills,
		FirstMessage:  spec.FirstMessage,
	}
	if spec.ConfigureStart != nil {
		spec.ConfigureStart(&req, pick)
	}
	started, err := d.sessionStart(withLocalRoleLaunch(ctx), req)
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
