package daemon

import (
	"context"
	"encoding/json"
	"os/exec"
	"regexp"
	"strings"
)

// claudeBackground describes one Claude Code background session. Every start
// of a Claude session by this daemon goes through it: the owner's start and
// resume, the merger, proposals, workers, the CTO and the wake fallback. The
// daemon owns the job, so a start needs no herdr pane and no TUI to approve
// it; viewing is a separate step (the view plan).
type claudeBackground struct {
	// Name is the job name shown in `claude agents`.
	Name string
	// Settings is the --settings JSON, when the session has any.
	Settings string
	// Resume is the native ID of the conversation to continue.
	Resume string
	// ModelArgs is the model selection, already as flags.
	ModelArgs []string
	// Flags are session specific flags that come right after --bg.
	Flags []string
	// FirstMessage is the first prompt of the job: of a new conversation, or
	// the next turn of a resumed one.
	FirstMessage string
	// NonOwnerFirstMessage says the owner did not write FirstMessage, so it
	// never counts as the owner's words (typed_prompts.go).
	NonOwnerFirstMessage bool
	// DropEnv names variables the launch must not inherit. The first launch can
	// start Claude's background service, and every session that service starts
	// later inherits the environment of that launch.
	DropEnv []string
	// StartRef is the unguessable start or session ID passed to the session's
	// MCP server and hooks (via AGENT_NET_START_ID or AGENT_NET_SESSION).
	// launchClaudeBackground waits for that announcement instead of scanning
	// session files or transcripts.
	StartRef string
	// CTO marks a CTO launch, so only cto-mcp may claim its start_ref.
	CTO bool
}

// claudeJobFailure is a background job that ended before it was a session, or
// a launch that printed an error. recoverable says a resume of an old
// conversation may work as a new conversation (the source is gone or the job
// crashed).
type claudeJobFailure struct {
	detail      string
	recoverable bool
	// ended says the job started and then ended, as opposed to a launch that
	// printed an error.
	ended bool
}

func (e *claudeJobFailure) Error() string { return "Claude background job failed: " + e.detail }

func recoverableClaudeResumeFailure(status, detail string) bool {
	lower := strings.ToLower(detail)
	return status == "crashed" || strings.Contains(lower, "crash") || (strings.Contains(lower, "source session") && strings.Contains(lower, "not found"))
}

// claudeBackgroundArgs is the one place that writes `claude --bg ...`. A test
// (TestClaudeBackgroundHasOneBuilder) fails when another file does it.
func claudeBackgroundArgs(s claudeBackground) []string {
	args := append([]string{"--bg"}, s.Flags...)
	if s.Name != "" {
		args = append(args, "--name", s.Name)
	}
	if s.Settings != "" {
		args = append(args, "--settings", s.Settings)
	}
	if s.Resume != "" {
		args = append(args, "--resume", s.Resume)
	}
	args = append(args, s.ModelArgs...)
	if s.FirstMessage != "" {
		args = append(args, "--", s.FirstMessage)
	}
	return args
}

// claudeSessionPATH reaches the session even when its background service was
// started earlier with a different environment.
func claudeSessionPATH(settings, path string) string {
	return claudeSessionEnv(settings, "PATH", path)
}

func claudeSessionEnv(settings, name, value string) string {
	doc := map[string]json.RawMessage{}
	if strings.TrimSpace(settings) != "" && json.Unmarshal([]byte(settings), &doc) != nil {
		return settings
	}
	if doc == nil {
		doc = map[string]json.RawMessage{}
	}
	env := map[string]json.RawMessage{}
	if raw := doc["env"]; len(raw) > 0 && json.Unmarshal(raw, &env) != nil {
		return settings
	}
	if env == nil {
		env = map[string]json.RawMessage{}
	}
	env[name], _ = json.Marshal(value)
	doc["env"], _ = json.Marshal(env)
	out, _ := json.Marshal(doc)
	return string(out)
}

// startBackground starts the Claude background session in dir and returns its
// session file. The caller holds claudeStartMu until the file is known, so
// discovery cannot register the session first. Records and lifetime rules
// belong to the caller.
func (d *Daemon) startBackground(ctx context.Context, bin, dir string, s claudeBackground, logPath string, env map[string]string, onJob func(string)) (claudeSessionFile, error) {
	if !s.NonOwnerFirstMessage || s.FirstMessage == "" {
		return d.launchClaudeBackground(ctx, bin, dir, s, logPath, env, onJob)
	}
	// The prompt hook can run before the launch returns, so the message is
	// known first and bound to the conversation when the launch names it.
	m := d.beginFirstMessage(s.FirstMessage, s.Resume)
	sf, err := d.launchClaudeBackground(ctx, bin, dir, s, logPath, env, func(id string) {
		d.firstMessageJob(m, id)
		if onJob != nil {
			onJob(id)
		}
	})
	native := ""
	if err == nil {
		native = sf.SessionID
	}
	d.endFirstMessage(m, native)
	return sf, err
}

// runClaudeBackground runs `claude --bg` for the spec and returns its output
// and the background job ID it printed (empty when it printed none). env is the
// complete process environment: the owner and worker launchers and the CTO
// each filter it differently. The output is returned also on failure, so the
// caller can read the trust prompt or the error detail from it.
func runClaudeBackground(ctx context.Context, bin, dir string, s claudeBackground, env []string) (out []byte, jobID string, err error) {
	cmd := exec.CommandContext(ctx, bin, claudeBackgroundArgs(s)...)
	cmd.Dir = dir
	cmd.Env = env
	out, err = cmd.CombinedOutput()
	// The job id is read also when the client failed. A client that a shutdown
	// killed has already backgrounded the job, and only its id can stop it.
	for _, re := range []*regexp.Regexp{claudeBgID, claudeBgBackgrounded} {
		if m := re.FindStringSubmatch(string(out)); m != nil {
			jobID = m[1]
			break
		}
	}
	return out, jobID, err
}
