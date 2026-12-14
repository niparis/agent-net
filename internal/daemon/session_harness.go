package daemon

import (
	"context"

	"github.com/niparis/agent-net/internal/protocol"
)

// sessionHarness starts and resumes the owner sessions of one harness. What
// only some harnesses do is a small optional interface below, as for launcher.
type sessionHarness interface {
	start(ctx context.Context, d *Daemon, in sessionStartInput) (protocol.StartedSession, error)
	resume(ctx context.Context, d *Daemon, in sessionResumeInput) (protocol.StartedSession, error)
}

// sessionStartPreparer has work to do before the start record is made.
type sessionStartPreparer interface {
	prepareStart(ctx context.Context, d *Daemon, in sessionStartPrepInput) (sessionStartPrepResult, error)
}

// sessionLiveAttacher can bring back a conversation that is still live here,
// so a resume starts nothing.
type sessionLiveAttacher interface {
	attachIfLive(ctx context.Context, d *Daemon, a protocol.AgentView) (protocol.StartedSession, bool, error)
}

// sessionAttachPreparer has work to do before a live session is registered again.
type sessionAttachPreparer interface {
	beforeAttachLive(ctx context.Context, d *Daemon, a protocol.AgentView, ls *localSession) error
}

// sessionWaker can reopen an offline session so queued messages are delivered.
type sessionWaker interface {
	wake(ctx context.Context, d *Daemon, a protocol.AgentView, token string, autonomy bool) error
}

// sessionStopper has its own way to stop a session. The others are stopped
// through their terminal (stopTerminalResult).
type sessionStopper interface {
	stop(ctx context.Context, d *Daemon, in sessionStopInput) (protocol.SessionStopResult, error)
}

// sessionCompacter is a harness whose idle or full owner sessions are compacted.
// compact reports whether the compaction is kept in the session's history.
type sessionCompacter interface {
	compactContext(ctx context.Context, d *Daemon, t autoCompactTarget) (tokens, limit int64, model string, busy, known bool)
	compact(ctx context.Context, d *Daemon, t autoCompactTarget, reason string) (record bool, err error)
}

// sessionModelProber can run one small test turn of a model, and read the
// answer of a role probe. The flags make the harness answer in a form that
// readAnswer can read from stdout; cleanup removes what the probe made.
type sessionModelProber interface {
	modelTestArgs(ctx context.Context, bin string, sel protocol.ModelSelection) ([]string, error)
	roleProbe() (flags []string, readAnswer func([]byte) string, cleanup func(), err error)
}

func probeNoCleanup() {}

// joinBlocks joins two instruction blocks with a blank line. An empty block is dropped.
func joinBlocks(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	return a + "\n\n" + b
}

type sessionStartInput struct {
	p                        protocol.SessionStartRequest
	r                        protocol.StartedSession
	bin                      string
	first                    startFirstMessage
	notify, relayed, created bool
}

type sessionStartPrepInput struct {
	p                   protocol.SessionStartRequest
	project             protocol.ProjectView
	sessionPath, branch string
	created             bool
}

// sessionStartPrepResult with early set answers the start before it launches.
type sessionStartPrepResult struct {
	early      *protocol.StartedSession
	mcpChoice  *protocol.MCPChoiceResult
	background bool
}

type sessionResumeInput struct {
	a            protocol.AgentView
	r            protocol.StartedSession
	socket, pane string
	trust        bool
}

type sessionStopInput struct {
	ls       *localSession
	info     protocol.SessionInfo
	id, name string
	result   protocol.SessionStopResult
}

func defaultSessionHarnesses() map[string]sessionHarness {
	return map[string]sessionHarness{"claude": claudeSessionHarness{}, "codex": codexSessionHarness{},
		"opencode": opencodeSessionHarness{}, "pi": piSessionHarness{}, "agy": agySessionHarness{}}
}

var bareSessionHarnesses = defaultSessionHarnesses()

// sessionHarness is nil for a harness agent-net has no owner sessions for. A
// daemon made without New, as in unit tests, has the default set.
func (d *Daemon) sessionHarness(name string) sessionHarness {
	if d.sessionHarnesses == nil {
		return bareSessionHarnesses[name]
	}
	return d.sessionHarnesses[name]
}
