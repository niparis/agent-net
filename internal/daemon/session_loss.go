package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A lasting owner session can leave discovery without agent-net stopping it:
// Claude Code's supervisor can end a background process, a Codex thread can
// leave the shared app server, and an OpenCode plugin connection can drop.
// When one goes from online to gone, the daemon tells the gateway. Claude also
// writes one log line with every fact it can still see, and a short reason.
// When its process is gone the gateway resumes the session while its lead is
// online: a permanent session should show as long as its lead does.
//
// The reads happen once, at the moment of loss, on top of what discovery
// already read.

// claudeLostSessionFile is the part of a session file that explains a loss.
type claudeLostSessionFile struct {
	Status   string `json:"status"`
	Kind     string `json:"kind"`
	Version  string `json:"version"`
	JobID    string `json:"jobId"`
	ExitCode *int   `json:"exitCode"`
}

// lostSessionGone returns the short reason for a lost session, and whether the
// gateway may resume it while its lead is online. A Codex or OpenCode session
// that leaves is gone; Claude is not while its process lives (it can leave
// discovery beside a live process, as on /clear). The caller must not hold d.mu.
func (d *Daemon) lostSessionGone(info protocol.SessionInfo, sessionID, stopToken string) (string, bool) {
	if info.Harness != "claude" {
		return "", info.Worker == nil && protocol.WakeHarness(info.Harness)
	}
	if info.Worker != nil || info.Mode != protocol.ModeBackground {
		return "", false
	}
	process := "gone"
	if token, alive := procTokenWithin(info.PID, lostExitWait); alive {
		process = "alive"
		if stopToken != "" && token != stopToken {
			process = "reused"
		}
	}

	// Discovery found this session in the file named after its pid. Read the
	// same file once more: it may be gone, or it may say what happened.
	sf := claudeLostSessionFile{}
	file := "gone"
	path := filepath.Join(d.cfg.ClaudeSessionsDir, strconv.Itoa(info.PID)+".json")
	switch raw, err := os.ReadFile(path); {
	case err == nil:
		file = "present"
		if json.Unmarshal(raw, &sf) != nil {
			file = "unreadable"
		}
	case !os.IsNotExist(err):
		file = "unreadable"
	}

	// The job state is Claude's own word on the session: done, stopped or
	// failed means the supervisor settled it. A settled job may carry the
	// exit status it settled on.
	job, jobState := sf.JobID, ""
	var exitCode *int
	if job != "" {
		if state, code, ok := claudeJobState(d.cfg.ClaudeSessionsDir, job); ok {
			jobState, exitCode = state, code
		} else {
			jobState = "unknown"
		}
	}
	if exitCode == nil {
		exitCode = sf.ExitCode
	}
	exit := ""
	if exitCode != nil {
		exit = " exit=" + strconv.Itoa(*exitCode)
	}

	// The background service is the supervisor that runs every background
	// session. Its roster is read raw: a roster whose supervisor has gone is
	// exactly what this line must report, and the verified read drops it.
	service, servicePID, serviceStarted, rosterUpdated := "unknown", 0, "", ""
	version := ""
	if roster, err := d.readClaudeRosterRaw(); err == nil {
		servicePID = roster.SupervisorPID
		rosterUpdated = unixMilliText(roster.UpdatedAt)
		if roster.SupervisorPID > 1 {
			service = "gone"
			if v, err := readProcView(roster.SupervisorPID); err == nil && !v.Zombie {
				service = "running"
				serviceStarted = v.Started.UTC().Format(time.RFC3339)
			}
		}
		// The roster names the version each session started on. A session
		// that left it keeps the version in its own file.
		version = claudeRosterVersion(roster, info.NativeID)
	}
	if version == "" {
		version = sf.Version
	}

	reason := claudeLossReason(process, file, job, jobState, service, version)
	d.Logf("claude.session.gone session=%s native=%s name=%q pid=%d process=%s%s file=%s file_status=%s file_kind=%s file_version=%s job=%s job_state=%s service=%s service_pid=%d service_started=%s roster_updated=%s claude=%s reason=%q",
		sessionID, info.NativeID, info.Name, info.PID, process, exit,
		file, sf.Status, sf.Kind, sf.Version, job, jobState,
		service, servicePID, serviceStarted, rosterUpdated, version, reason)
	return reason, process != "alive"
}

// lostExitWait bounds how long a loss waits for a process that still runs.
// Claude removes a session's file as the process ends, so the file can be gone
// while the process is still exiting, and the process has to be gone for the
// gateway to resume the session.
const lostExitWait = 2 * time.Second

// procTokenWithin is procToken, but a process still running is polled until it
// exits or the wait is over. It returns the last reading.
func procTokenWithin(pid int, wait time.Duration) (string, bool) {
	deadline := time.Now().Add(wait)
	for {
		token, alive := procToken(pid)
		if !alive || !time.Now().Before(deadline) {
			return token, alive
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// claudeLossReason is the short plain sentence a reader gets on the session.
func claudeLossReason(process, file, job, jobState, service, version string) string {
	var parts []string
	switch process {
	case "gone":
		parts = append(parts, "process gone")
	case "reused":
		parts = append(parts, "process number reused")
	default:
		parts = append(parts, "process still running")
	}
	switch file {
	case "present":
		parts = append(parts, "session file present")
	case "unreadable":
		parts = append(parts, "session file unreadable")
	default:
		parts = append(parts, "session file gone")
	}
	if job != "" {
		if jobState == "" || jobState == "unknown" {
			parts = append(parts, "job state unknown")
		} else {
			parts = append(parts, "job "+jobState)
		}
	}
	switch service {
	case "running":
		parts = append(parts, "Claude's background service running")
	case "gone":
		parts = append(parts, "Claude's background service not running")
	default:
		parts = append(parts, "Claude's background service unknown")
	}
	if version != "" {
		parts = append(parts, "Claude Code "+version)
	}
	return strings.Join(parts, ", ")
}

// claudeRosterVersion is the Claude Code version of the lost session, or ""
// when the roster does not list it. It never reports another session's
// version: a session that left the roster keeps the version in its own file.
func claudeRosterVersion(r claudeRoster, native string) string {
	keys := make([]string, 0, len(r.Workers))
	for key := range r.Workers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		w := r.Workers[key]
		if (w.SessionID == native || (key != "" && strings.HasPrefix(native, key))) && w.CliVersion != "" {
			return w.CliVersion
		}
	}
	return ""
}

func unixMilliText(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}
