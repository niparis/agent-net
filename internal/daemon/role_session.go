package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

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

// Composable role sessions (decision 0203). A managed role declares what its
// launch carries in a roleSpec, and the launch code has no branch on the role's
// name.

// roleSpec describes a composable managed role session. Roles differ only in
// their MCP access profile, initial prompt, skills and folder.
type roleSpec struct {
	Name          string
	ErrorLabel    string
	MCPProfile    toolcatalog.Role
	AutoMemoryOff bool
	FullPower     bool
	Folder        func() string
	InitialPrompt string
	Skills        []string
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

func (s roleSpec) errorLabel() string {
	if s.ErrorLabel != "" {
		return s.ErrorLabel
	}
	return "the " + s.Name
}

// roleHarnessMove is how a role moves to the harness its pick names. The
// role starts fresh when the harness changes or the pick asks for a new
// conversation.
type roleHarnessMove struct {
	// Current is the harness the role runs on now.
	Current string
	Pick    func(context.Context) (protocol.RolePickResult, error)
	// Clear drops a harness's stored conversation, so the next start opens a
	// new one.
	Clear func(harness string) error
}

// pickRoleHarness asks the role's pick which harness and model may start,
// and moves the role onto it. A switch to another harness, or a pick that
// asks for a new conversation after the current model failed a locked check,
// drops the stored conversation so the role starts with its charter and
// gateway notes.
func (d *Daemon) pickRoleHarness(ctx context.Context, m roleHarnessMove) (protocol.RolePickResult, error) {
	pick, err := m.Pick(ctx)
	if err != nil {
		return pick, err
	}
	if pick.Harness != m.Current || pick.NewConversation {
		if err := m.Clear(pick.Harness); err != nil {
			return pick, err
		}
	}
	return pick, nil
}

func sameRoleDir(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if real, err := filepath.EvalSymlinks(a); err == nil {
		a = real
	}
	if real, err := filepath.EvalSymlinks(b); err == nil {
		b = real
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// claudeStartSlack allows for a process start time that is read to the second,
// and on Linux counted from a boot time that is also whole seconds.
const claudeStartSlack = 2 * time.Second

// sameClaudeProcess says whether the live process pid, with its procToken, is
// the one that wrote a session file. A crashed job can leave its file behind,
// and the system then gives its pid to another process.
//
// procStart is what Claude Code read for itself: clock ticks on Linux, the text
// of `ps -o lstart=` on macOS, in UTC or the local zone. Not every session file
// has it. Then the process must not have started after startedAt, the time the
// file says the session began. A file with neither proves nothing.
func sameClaudeProcess(pid int, token, procStart string, startedAt int64) bool {
	started, known := procStartTime(pid)
	if procStart != "" {
		own := startToken(procStart)
		return own == token || known && own == startToken(started.UTC().Format(psStartLayout))
	}
	return known && startedAt > 0 && !started.After(time.UnixMilli(startedAt).Add(claudeStartSlack))
}

// readRoleClaudeBg reads the session file of pid and says whether it is a live
// background job named name that runs in the role's private folder dir.
func readRoleClaudeBg(sessions string, pid int, dir, name string) (claudeSessionFile, bool) {
	raw, err := os.ReadFile(filepath.Join(sessions, strconv.Itoa(pid)+".json"))
	if err != nil {
		return claudeSessionFile{}, false
	}
	var sf struct {
		claudeSessionFile
		Cwd       string `json:"cwd"`
		Name      string `json:"name"`
		ProcStart string `json:"procStart"`
		StartedAt int64  `json:"startedAt"`
	}
	if json.Unmarshal(raw, &sf) != nil || pid <= 1 || sf.PID != pid || sf.SessionID == "" || sf.Kind != "bg" || sf.JobID == "" || sf.Name != name || !sameRoleDir(sf.Cwd, dir) {
		return claudeSessionFile{}, false
	}
	token, alive := procToken(pid)
	return sf.claudeSessionFile, alive && sameClaudeProcess(pid, token, sf.ProcStart, sf.StartedAt)
}

// findRoleClaudeBg is readRoleClaudeBg over every session file. An empty ref
// matches any job, so one that a daemon restart left running is found.
func findRoleClaudeBg(sessions, dir, name, ref string) (claudeSessionFile, bool) {
	// No job runs in a folder that was never made. Most machines have none, and
	// every Claude hook may ask.
	if !isDir(dir) {
		return claudeSessionFile{}, false
	}
	entries, err := os.ReadDir(sessions)
	if err != nil {
		return claudeSessionFile{}, false
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(strings.TrimSuffix(entry.Name(), ".json"))
		if err != nil || entry.Name() != strconv.Itoa(pid)+".json" {
			continue
		}
		if sf, ok := readRoleClaudeBg(sessions, pid, dir, name); ok && (ref == "" || sf.JobID == ref) {
			return sf, true
		}
	}
	return claudeSessionFile{}, false
}

// claudeBgJobState reads a background job's state and detail. Terminal
// failure states are authoritative: a session file can appear before a resume
// fails. Claude Code writes {"state": ..., "detail": ...}; older builds used
// status and error, so both are read.
func claudeBgJobState(sessions, ref string) (string, string) {
	if filepath.Base(ref) != ref {
		return "", ""
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(sessions), "jobs", ref, "state.json"))
	if err != nil {
		return "", ""
	}
	var state struct {
		State  string          `json:"state"`
		Detail json.RawMessage `json:"detail"`
		Status string          `json:"status"`
		Error  json.RawMessage `json:"error"`
	}
	if json.Unmarshal(raw, &state) != nil {
		return "", ""
	}
	status := state.State
	if status == "" {
		status = state.Status
	}
	detail := strings.Trim(string(state.Detail), `"`)
	if detail == "" || detail == "null" {
		detail = strings.Trim(string(state.Error), `"`)
	}
	if detail == "" || detail == "null" {
		detail = status
	}
	return strings.ToLower(status), claudeCTOErrorOutput([]byte(detail))
}

// claudeJobEnded reports a job state that means the background job is gone.
// A live job can be done between turns. For that and unknown states, the
// process check decides whether it is still alive.
func claudeJobEnded(state string) bool {
	switch state {
	case "failed", "crashed", "killed", "stopped":
		return true
	}
	return false
}
