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

// A lasting Claude background session belongs to the owner, not to agent-net:
// Claude Code's own supervisor runs it, and it can leave discovery without
// agent-net stopping it. A Claude Code update can restart that supervisor, and
// a session can go with it. When a session like that goes from online to gone,
// the daemon writes one log line with every fact it can still see, and sends a
// short reason to the gateway so the session event says why it went offline.
//
// The reads happen once, at the moment of loss, on top of what discovery
// already read. Nothing is restarted.

// claudeLostSessionFile is the part of a session file that explains a loss.
type claudeLostSessionFile struct {
	Status  string `json:"status"`
	Kind    string `json:"kind"`
	Version string `json:"version"`
	JobID   string `json:"jobId"`
}

// claudeSessionGone writes the loss line for a lasting Claude background
// session and returns the short reason for the gateway. It returns "" for any
// other session. The caller must not hold d.mu: these reads touch files and
// the process table.
func (d *Daemon) claudeSessionGone(info protocol.SessionInfo, sessionID, stopToken string) string {
	if info.Harness != "claude" || info.Worker != nil || info.Mode != protocol.ModeBackground {
		return ""
	}
	process := "gone"
	if token, alive := procToken(info.PID); alive {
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
	// failed means the supervisor settled it.
	job, jobState := sf.JobID, ""
	if job != "" {
		if state, ok := claudeJobState(d.cfg.ClaudeSessionsDir, job); ok {
			jobState = state
		} else {
			jobState = "unknown"
		}
	}

	// The background service is the supervisor that runs every background
	// session. Its roster is read raw: a roster whose supervisor has gone is
	// exactly what this line must report, and the verified read drops it.
	service, servicePID, serviceStarted, rosterUpdated := "unknown", 0, "", ""
	version := ""
	if roster, ok := d.readClaudeRosterAny(); ok {
		servicePID = roster.SupervisorPID
		rosterUpdated = unixMilliText(roster.UpdatedAt)
		if roster.SupervisorPID > 1 {
			service = "gone"
			if v, err := readProcView(roster.SupervisorPID); err == nil && !v.Zombie {
				service = "running"
				serviceStarted = v.Started.UTC().Format(time.RFC3339)
			}
		}
		// The roster names the version the service runs now, which can be one
		// update newer than the version the lost session started on.
		version = claudeRosterVersion(roster, info.NativeID)
	}
	if version == "" {
		version = sf.Version
	}

	reason := claudeLossReason(process, file, job, jobState, service, version)
	d.Logf("claude.session.gone session=%s native=%s name=%q pid=%d process=%s exit=unknown file=%s file_status=%s file_kind=%s file_version=%s job=%s job_state=%s service=%s service_pid=%d service_started=%s roster_updated=%s claude=%s reason=%q",
		sessionID, info.NativeID, info.Name, info.PID, process,
		file, sf.Status, sf.Kind, sf.Version, job, jobState,
		service, servicePID, serviceStarted, rosterUpdated, version, reason)
	return reason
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

// readClaudeRosterAny reads the roster even when its supervisor is gone or its
// age would make the verified read refuse it.
func (d *Daemon) readClaudeRosterAny() (claudeRoster, bool) {
	path := d.claudeRosterFile()
	if path == "" {
		return claudeRoster{}, false
	}
	readFile := d.cfg.readClaudeRosterFile
	if readFile == nil {
		readFile = os.ReadFile
	}
	raw, err := readFile(path)
	if err != nil {
		return claudeRoster{}, false
	}
	var r claudeRoster
	if json.Unmarshal(raw, &r) != nil {
		return claudeRoster{}, false
	}
	return r, true
}

// claudeRosterVersion is the Claude Code version of the lost session, or the
// version its service runs now.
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
	for _, key := range keys {
		if v := r.Workers[key].CliVersion; v != "" {
			return v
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
