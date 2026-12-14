package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/niparis/agent-net/internal/claudetrust"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/redact"
)

type claudeCTOHarness struct{}

func (claudeCTOHarness) name() string { return "claude" }

// The CTO's Claude is an ordinary `claude --bg` session in a private folder
// (decision 0203): the Claude adapter discovers it, delivers to it and reads
// it. The daemon keeps only its ids, and tells it apart from other sessions by
// that folder and name, for the cto-mcp channel and the owner gate.

// ctoClaudeSessionFile reads the session file Claude Code keeps for pid and
// says whether it is a live CTO job that no stop is ending. The caller does not
// hold cto.mu.
func (d *Daemon) ctoClaudeSessionFile(pid int) (claudeSessionFile, bool) {
	sf, ok := readRoleClaudeBg(d.cfg.ClaudeSessionsDir, pid, d.ctoClaudeDir(), ctoClaudeJobName)
	if !ok || sf.Status == "exited" {
		return sf, false
	}
	d.cto.mu.Lock()
	stopping := d.claudeCTOStopping[sf.JobID]
	d.cto.mu.Unlock()
	state, _ := claudeBgJobState(d.cfg.ClaudeSessionsDir, sf.JobID)
	return sf, !stopping && !claudeJobEnded(state)
}

// claudeCTONative is the conversation of the tracked CTO job, or "". Every
// Claude hook asks, so it needs no lock.
func (d *Daemon) claudeCTONative() string {
	if id := d.claudeCTONativeID.Load(); id != nil {
		return *id
	}
	return ""
}

func (d *Daemon) setClaudeCTONative(id string) { d.claudeCTONativeID.Store(&id) }

// claudeCTOStored is the stored conversation of the CTO's Claude, or "". Unlike
// claudeCTOSession it never waits for the store, so a hook may ask.
func (d *Daemon) claudeCTOStored() string {
	if id := d.claudeCTOStoredID.Load(); id != nil {
		return *id
	}
	return ""
}

// reloadClaudeCTOStored copies the stored conversation to memory. A write that
// ran during the read keeps its newer value.
func (d *Daemon) reloadClaudeCTOStored() error {
	old := d.claudeCTOStoredID.Load()
	id, err := d.claudeCTOSession()
	if err != nil {
		return err
	}
	d.claudeCTOStoredID.CompareAndSwap(old, &id)
	return nil
}

func (d *Daemon) activeClaudeCTOPID() int {
	d.cto.mu.Lock()
	defer d.cto.mu.Unlock()
	return d.claudeCTOPID
}

func (d *Daemon) activeClaudeCTOJobID() string {
	d.cto.mu.Lock()
	defer d.cto.mu.Unlock()
	return d.claudeCTOJobID
}

func (d *Daemon) claudeCTOLive() bool {
	pid := d.activeClaudeCTOPID()
	if pid == 0 {
		return false
	}
	_, ok := d.ctoClaudeSessionFile(pid)
	return ok
}

// recordClaudeCTOLocked keeps the ids of the CTO's job. It reports whether that
// is another job than the one tracked before. The caller holds cto.mu.
func (d *Daemon) recordClaudeCTOLocked(sf claudeSessionFile) bool {
	other := d.claudeCTOJobID != sf.JobID
	if other {
		// Nobody named the model of a job this daemon did not start, so it
		// counts as any model until a start names one.
		d.claudeCTOModel = ""
	}
	d.claudeCTOJobID, d.claudeCTOPID = sf.JobID, sf.PID
	d.setClaudeCTONative(sf.SessionID)
	return other
}

// syncClaudeCTO follows what discovery saw in the CTO's folder. The tracked job
// stays while it runs, so a second session file cannot take its place as the
// root cto-mcp admits.
func (d *Daemon) syncClaudeCTO(infos []protocol.SessionInfo) {
	d.cto.mu.Lock()
	pid, job := d.claudeCTOPID, d.claudeCTOJobID
	d.cto.mu.Unlock()
	var sf claudeSessionFile
	live := false
	if pid != 0 {
		sf, live = d.ctoClaudeSessionFile(pid)
	}
	for _, in := range infos {
		if !live {
			sf, live = d.ctoClaudeSessionFile(in.PID)
		}
	}
	adopted := false
	if live {
		d.cto.mu.Lock()
		// A stop may have detached the job since the file was read.
		if live = !d.claudeCTOStopping[sf.JobID]; live {
			adopted = d.recordClaudeCTOLocked(sf)
		}
		d.cto.mu.Unlock()
	}
	if adopted {
		d.Logf("cto.start harness=claude mode=adopted")
	}
	if d.claudeCTOSeen.Swap(live) == live {
		return
	}
	// A stop of this daemon's own cleared the flag, so this job ended by itself.
	if !live {
		state, detail := claudeBgJobState(d.cfg.ClaudeSessionsDir, job)
		event := "cto.stop harness=claude reason=job_ended"
		if state == "failed" || state == "crashed" {
			event = "cto.crash harness=claude reason=job_ended"
		}
		d.Logf("%s state=%q detail=%q", event, claudeCTOErrorOutput([]byte(state)), detail)
	}
	d.scheduleCTOPresence()
}

// IsClaudeCTOJob says whether job is the Claude background job of the CTO's
// conversation. The Claude adapter compacts that job at the cto agent level,
// and the owner's open attach client does not stop it.
func (d *Daemon) IsClaudeCTOJob(job string) bool {
	if job == "" {
		return false
	}
	d.cto.mu.Lock()
	tracked := d.claudeCTOJobID
	d.cto.mu.Unlock()
	if tracked != "" {
		return job == tracked
	}
	_, ok := findRoleClaudeBg(d.cfg.ClaudeSessionsDir, d.ctoClaudeDir(), ctoClaudeJobName, job)
	return ok
}

// releaseClaudeCTOLocked forgets the CTO's Claude job without ending it. The
// caller holds cto.mu.
func (d *Daemon) releaseClaudeCTOLocked() {
	d.claudeCTOJobID, d.claudeCTOModel, d.claudeCTOPID = "", "", 0
	d.setClaudeCTONative("")
	d.claudeCTOSeen.Store(false)
}

// detachClaudeCTOLocked forgets the CTO's Claude job under cto.mu and returns
// the rest of its stop, which runs after cto.mu is released (B12).
func (d *Daemon) detachClaudeCTOLocked(reason string) ctoStop {
	job, pid := d.claudeCTOJobID, d.claudeCTOPID
	d.releaseClaudeCTOLocked()
	if job != "" {
		d.markClaudeCTOStoppingLocked(job)
	}
	return ctoStop{func() { d.stopClaudeCTOJob(job, pid, reason) }}
}

// markClaudeCTOStoppingLocked hides job from discovery and the peer check while
// its stop runs: its process and session file live until `claude stop` returns.
func (d *Daemon) markClaudeCTOStoppingLocked(job string) {
	if d.claudeCTOStopping == nil {
		d.claudeCTOStopping = map[string]bool{}
	}
	d.claudeCTOStopping[job] = true
}

// claudeStopGrace is how long the CTO's job gets to end by itself after
// `claude stop` returns, before it is killed.
const claudeStopGrace = 3 * time.Second

// stopClaudeCTOJob ends the detached job. An empty job means the daemon tracked
// none, so one that a restart left running is looked up.
func (d *Daemon) stopClaudeCTOJob(job string, pid int, reason string) {
	if job == "" {
		sf, ok := findRoleClaudeBg(d.cfg.ClaudeSessionsDir, d.ctoClaudeDir(), ctoClaudeJobName, "")
		if !ok {
			return
		}
		d.cto.mu.Lock()
		if d.claudeCTOStopping[sf.JobID] {
			d.cto.mu.Unlock()
			return
		}
		d.markClaudeCTOStoppingLocked(sf.JobID)
		d.cto.mu.Unlock()
		job, pid = sf.JobID, sf.PID
	}
	token, alive := procToken(pid)
	(claudeLauncher{}).stopID(d, job)
	// A kill of PID 0 or 1 would reach this daemon's own process group, or all.
	if pid > 1 && alive {
		// `claude stop` returns before the job is gone, and it may still be
		// writing its transcript.
		if now, still := procTokenWithin(pid, claudeStopGrace); still && now == token {
			if pgid, err := syscall.Getpgid(pid); err == nil && pgid == pid {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			} else {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	}
	d.cto.mu.Lock()
	delete(d.claudeCTOStopping, job)
	d.cto.mu.Unlock()
	d.Logf("cto.stop harness=claude reason=%s", reason)
	d.scheduleCTOPresence()
}

const claudeCTORestartNotice = "The CTO's Claude conversation was closed by Claude Code; started a new one."

// withoutEnvKey returns env without any entry for key.
func withoutEnvKey(env []string, key string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); k != key {
			out = append(out, kv)
		}
	}
	return out
}

func claudeTrustPrompt(output []byte) bool {
	text := strings.ToLower(string(output))
	return strings.Contains(text, "trust") && (strings.Contains(text, "workspace") || strings.Contains(text, "project") || strings.Contains(text, "folder"))
}

func claudeCTOErrorOutput(output []byte) string {
	lines := strings.Split(string(output), "\n")
	if len(lines) > 2 {
		lines = lines[:2]
	}
	for i, line := range lines {
		lines[i] = redact.Args(strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return ' '
			}
			return r
		}, line)))
	}
	return redact.Cut(redact.Secrets(strings.TrimSpace(strings.Join(lines, " · "))), 500)
}

// ensureClaudeCTO returns the CTO's running Claude job when it fits the
// conversation and model, and otherwise replaces it with one started like any
// background session. restarted says Claude Code refused the old conversation
// and a new one began. The caller holds ctoDispatchMu, which keeps starts and
// stops apart; cto.mu is never held across the start (B12).
func (d *Daemon) ensureClaudeCTO(ctx context.Context, resume, model string) (sf claudeSessionFile, restarted bool, err error) {
	sessions, dir := d.cfg.ClaudeSessionsDir, d.ctoClaudeDir()
	d.cto.mu.Lock()
	job, running := d.claudeCTOJobID, d.claudeCTOModel
	d.cto.mu.Unlock()
	found := false
	if job != "" {
		sf, found = findRoleClaudeBg(sessions, dir, ctoClaudeJobName, job)
	}
	if !found {
		sf, found = findRoleClaudeBg(sessions, dir, ctoClaudeJobName, "")
	}
	ended := false
	if found {
		state, _ := claudeBgJobState(sessions, sf.JobID)
		ended = claudeJobEnded(state)
		if sf.JobID != job {
			running = ""
		}
		if !ended && (running == "" || running == model) && (resume == "" || sf.SessionID == resume) {
			d.cto.mu.Lock()
			adopted := d.recordClaudeCTOLocked(sf)
			d.claudeCTOModel = model
			d.cto.mu.Unlock()
			if adopted {
				d.Logf("cto.start harness=claude mode=adopted")
			}
			if !d.claudeCTOSeen.Swap(true) {
				d.scheduleCTOPresence()
			}
			return sf, false, nil
		}
	}
	if found || job != "" {
		reason := "configuration_change"
		if !found || ended {
			reason = "job_ended"
		}
		d.cto.mu.Lock()
		if found {
			d.recordClaudeCTOLocked(sf)
		}
		stop := d.detachClaudeCTOLocked(reason)
		d.cto.mu.Unlock()
		// The old job ends before the new one starts, so both never run.
		stop.run()
	}
	// A cto-mcp child may say hello before the new job is recorded below.
	d.claudeCTOStarting.Store(true)
	defer d.claudeCTOStarting.Store(false)
	sf, restarted, err = d.newClaudeCTOJob(ctx, resume, model)
	if err != nil {
		return claudeSessionFile{}, false, err
	}
	if d.cfg.testClaudeCTOStarted != nil {
		d.cfg.testClaudeCTOStarted(sf)
	}
	d.Logf("cto.start harness=claude mode=started")
	d.scheduleCTOPresence()
	if restarted {
		d.Logf("%s", claudeCTORestartNotice)
	} else if resume != "" && resume != sf.SessionID {
		d.Logf("CTO Claude resumed as a copy: %s -> %s", resume, sf.SessionID)
	}
	return sf, restarted, nil
}

var errClaudeCTOGone = errors.New("CTO Claude session did not start: its process is gone")

// newClaudeCTOJob starts the CTO's job with the CTO's role options and records
// it. A conversation that Claude Code cannot resume gives way to a new one.
func (d *Daemon) newClaudeCTOJob(ctx context.Context, resume, model string) (claudeSessionFile, bool, error) {
	bin, err := d.harnessBinary("claude")
	if err != nil {
		return claudeSessionFile{}, false, err
	}
	dir := d.ctoClaudeDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return claudeSessionFile{}, false, err
	}
	if err := claudetrust.Set(dir); err != nil {
		return claudeSessionFile{}, false, fmt.Errorf("trust CTO Claude directory: %w", err)
	}
	// The prompt may read the gateway, so it is built after the cheap checks.
	in := d.ctoClaudeStartInput(ctx)
	in.Model = model
	// The CTO's own skill is written as part of a start, so only a start puts
	// it there.
	d.prepareCTOSkillForStart("claude")
	start := func(resume string) (claudeSessionFile, error) {
		in.Resume = resume
		spec := d.claudeStartSpec(in)
		spec.Settings = claudeSessionPATH(spec.Settings, d.sessionSearchPATH())
		launch, cancel := context.WithTimeout(ctx, d.workerSettings("").StartTimeout)
		defer cancel()
		d.claudeStartMu.Lock()
		defer d.claudeStartMu.Unlock()
		sf, err := d.startBackground(launch, bin, dir, spec, "", nil, nil)
		if err == nil {
			if _, alive := procToken(sf.PID); !alive {
				return sf, errClaudeCTOGone
			}
			// Discovery takes claudeStartMu too, so it first sees this job as
			// the tracked one, not as one to adopt and log as a second start.
			d.cto.mu.Lock()
			d.recordClaudeCTOLocked(sf)
			d.claudeCTOModel = model
			d.cto.mu.Unlock()
			d.claudeCTOSeen.Store(true)
		}
		var failure *claudeJobFailure
		if errors.As(err, &failure) && failure.ended {
			d.Logf("cto.crash harness=claude reason=startup_job_failed detail=%q", failure.detail)
		}
		return sf, err
	}
	sf, err := start(resume)
	restarted := false
	var failure *claudeJobFailure
	if resume != "" && errors.As(err, &failure) && failure.recoverable {
		sf, err = start("")
		restarted = err == nil
	}
	if err != nil {
		if errors.As(err, &failure) || errors.Is(err, errClaudeCTOGone) || strings.Contains(err.Error(), "does not trust") {
			return claudeSessionFile{}, false, err
		}
		return claudeSessionFile{}, false, fmt.Errorf("start CTO Claude: %w", err)
	}
	return sf, restarted, nil
}

func (claudeCTOHarness) send(ctx context.Context, d *Daemon, text string) (any, error) {
	return d.claudeCTOSend(ctx, text, "")
}

func (claudeCTOHarness) sendSystem(ctx context.Context, d *Daemon, label, text string) (any, error) {
	return d.claudeCTOSend(ctx, text, label)
}

// claudeCTOSend delivers text to the CTO's Claude conversation through the
// Claude adapter, as to any session. An empty label is the owner's words; a
// label marks agent-net's own notice.
func (d *Daemon) claudeCTOSend(ctx context.Context, text, label string) (any, error) {
	settings, err := d.ctoSettings(ctx, protocol.CTOSettingsRequest{})
	if err != nil {
		return nil, err
	}
	old, err := d.claudeCTOSession()
	if err != nil {
		return nil, err
	}
	sf, _, err := d.ensureClaudeCTO(ctx, old, settings.ClaudeModel)
	if err != nil {
		return nil, err
	}
	if err = d.saveClaudeCTOSession(old, sf.SessionID); err != nil {
		return nil, err
	}
	a, ok := d.adapters["claude"]
	if !ok {
		return nil, errors.New("Claude adapter is not available")
	}
	msgID, _ := ctx.Value(ctoMessageIDKey{}).(string)
	if msgID == "" {
		msgID = protocol.NewToken()
	}
	m := protocol.Message{ID: msgID, To: d.ctoSessionID(), Type: protocol.TypeRequest, FromName: "owner", FromHarness: protocol.OwnerHarness, Body: text}
	if label != "" {
		m.Type, m.From, m.FromName, m.FromHarness = protocol.TypeNotification, "agent-net", "agent-net", "agent-net"
		// The adapter shows this body as agent-net's own text, so what a peer
		// wrote in it must not look like agent-net's markers.
		m.Body = ctoSystemPromptText(label, protocol.NeutralizeMarkers(text))
	}
	target := protocol.SessionInfo{Harness: "claude", NativeID: sf.SessionID, SessionID: m.To, Cwd: d.ctoClaudeDir()}
	deadline, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		// The adapter may not have seen a new session yet. A write that may
		// have arrived is never repeated (decision 0053).
		res := a.Deliver(deadline, target, m)
		if res.Delivered {
			return map[string]string{"session_id": sf.SessionID}, nil
		}
		if !res.Uncertain {
			select {
			case <-deadline.Done():
			case <-time.After(50 * time.Millisecond):
				continue
			}
		}
		return nil, fmt.Errorf("send to CTO Claude: %s", res.Detail)
	}
}

// saveClaudeCTOSession stores the conversation the CTO's Claude runs now,
// which a resume can change from oldID, and moves the recorded actions to it.
func (d *Daemon) saveClaudeCTOSession(oldID, id string) error {
	if err := d.setCTOConversation("claude", id); err != nil {
		return err
	}
	_, err := d.st.db.Exec(`UPDATE cto_actions SET session_id=? WHERE (session_id='' OR session_id=?) AND harness='claude'`, id, oldID)
	return err
}

func (d *Daemon) claudeCTOSession() (string, error) {
	return d.ctoConversation("claude")
}

// newConversation ends the Claude conversation. ctoDispatchMu keeps a send from
// starting one meanwhile, and cto.mu is not held across the gateway call (B12).
func (claudeCTOHarness) newConversation(ctx context.Context, d *Daemon) (any, error) {
	data, err := d.call(ctx, "cto.graph_latest", nil)
	if err != nil {
		return nil, err
	}
	var latest struct {
		ID int64 `json:"id"`
	}
	if err = json.Unmarshal(data, &latest); err != nil {
		return nil, err
	}
	d.cto.mu.Lock()
	stop := d.detachClaudeCTOLocked("new_conversation")
	d.cto.mu.Unlock()
	stop.run()
	if err = d.resetClaudeCTO(latest.ID); err != nil {
		return nil, err
	}
	return struct{}{}, nil
}

// resetClaudeCTO records the graph id that the next conversation starts after
// and drops the stored conversation. The run is already detached and stopped;
// ctoDispatchMu keeps a send from storing a conversation in between.
func (d *Daemon) resetClaudeCTO(graphAfter int64) error {
	tx, err := d.st.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`DELETE FROM cto_actions WHERE session_id='' AND harness='claude'`); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO cto(id,session_id,claude_graph_after) VALUES(1,'',?) ON CONFLICT(id) DO UPDATE SET claude_graph_after=excluded.claude_graph_after`, graphAfter); err != nil {
		return err
	}
	if err = setCTOConversationExec(tx, "claude", ""); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	return d.reloadClaudeCTOStored()
}

func (claudeCTOHarness) events(ctx context.Context, d *Daemon, index int) (protocol.CTOEvents, error) {
	// The settings come from the gateway, so they are read before cto.mu.
	settings, err := d.ctoSettings(ctx, protocol.CTOSettingsRequest{})
	if err != nil {
		return protocol.CTOEvents{Messages: []json.RawMessage{}, Actions: []protocol.CTOAction{}}, err
	}
	return d.claudeCTOEvents(ctx, settings, index)
}

// claudeCTOEvents takes the settings from its caller, so one poll asks the
// gateway once.
func (d *Daemon) claudeCTOEvents(ctx context.Context, settings protocol.CTOSettings, index int) (protocol.CTOEvents, error) {
	out := protocol.CTOEvents{Messages: []json.RawMessage{}, Actions: []protocol.CTOAction{}, Model: settings.ClaudeModel}
	id, err := d.claudeCTOSession()
	if err != nil {
		return out, err
	}
	if err = d.st.db.QueryRow(`SELECT claude_graph_after FROM cto WHERE id=1`).Scan(&out.GraphAfter); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	rows, err := d.st.db.Query(`SELECT id,text,at FROM cto_actions WHERE session_id=? AND harness='claude' ORDER BY id`, id)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var a protocol.CTOAction
		if err = rows.Scan(&a.ID, &a.Text, &a.At); err != nil {
			rows.Close()
			return out, err
		}
		out.Actions = append(out.Actions, a)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, err
	}
	if id == "" {
		return out, nil
	}
	messages, err := d.claudeCTOMessages(ctx, id)
	if err != nil {
		return out, err
	}
	out.Next = len(messages)
	if index >= 0 && index < len(messages) {
		out.Messages = messages[index:]
	}
	return out, nil
}

// claudeCTOMessages is the newest page of the conversation, as the Claude
// adapter reads it for any session.
func (d *Daemon) claudeCTOMessages(ctx context.Context, id string) ([]json.RawMessage, error) {
	a, ok := d.adapters["claude"].(TextProvider)
	if !ok {
		return nil, nil
	}
	info := protocol.SessionInfo{Harness: "claude", NativeID: id, Cwd: d.ctoClaudeDir()}
	page, err := a.Text(ctx, info, protocol.TextQuery{Limit: protocol.TextMaxLimit})
	// A conversation has no transcript until its first turn.
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	messages := make([]json.RawMessage, 0, len(page.Entries))
	for _, e := range page.Entries {
		b, _ := json.Marshal(map[string]any{"type": e.Role, "text": e.Text, "tool": e.Tool, "cursor": e.Cursor, "time": map[string]int64{"created": e.Time}})
		messages = append(messages, b)
	}
	return messages, nil
}
