package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/claudetrust"
	"github.com/niparis/agent-net/internal/lowprio"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/providererr"
)

// The Claude Code worker (decision 0002 W16, decision 0008).
//
// A worker is a Claude Code background session: `claude --bg`, not `claude -p`.
// The owner can `claude attach <id>` to it at any time, to watch it or to answer
// a permission prompt it waits on.
//
// Facts from Claude Code 2.1.312, checked on the real CLI:
//
//   - `claude --bg` starts the session in Claude's own background service and
//     returns at once. It prints "backgrounded · <id> · <name>" and
//     "claude stop <id>". The session is not a child of this daemon, and the
//     environment of the command is NOT passed on to it.
//   - The id is the first 8 characters of the session ID. The session writes
//     ~/.claude/sessions/<pid>.json with kind "bg", the same sessionId and
//     "jobId" set to the id, and an inbox socket (messagingSocketPath). The
//     Claude adapter finds it there like any session.
//   - `--settings <json>` reaches the session. "crossSessionInbound":"accept"
//     lets the agent-net messages in, and "env" is the way to set variables for
//     the session and its MCP servers (AGENT_NET_SOCKET). The user's own
//     settings.json is not touched.
//   - The agent-net MCP server (user scope) loads in the session as its child,
//     so agent_handback and agent_message_reply are there. The user's copy may be older
//     than this daemon, so the worker gets `--mcp-config` with this daemon's own
//     binary: a server of the same name there replaces the user's, for this
//     session only.
//   - The session process is the leader of its own process group.
//     `claude stop <id>` ends it and removes its session file.
//
// So the process of a worker is found from the session file, the binding is the
// session ID (the worker flag is put on the session the adapter discovers), and
// ending is `claude stop`, with the kill of the group as the fallback.
type claudeLauncher struct{}

var claudeBgID = regexp.MustCompile(`claude stop ([0-9A-Za-z-]+)`)

// claudeBgBackgrounded is the first line of the output, which a killed client
// may have printed without the lines that follow it.
var claudeBgBackgrounded = regexp.MustCompile(`backgrounded\s+\S+\s+([0-9A-Za-z-]+)`)

// claudeSessionFile is the part of a session file that matters here.
type claudeSessionFile struct {
	Status    string `json:"status"`
	PID       int    `json:"pid"`
	SessionID string `json:"sessionId"`
	JobID     string `json:"jobId"`
	Kind      string `json:"kind"`
	Cwd       string `json:"cwd"`
}

func (claudeLauncher) start(ctx context.Context, d *Daemon, w *worker) error {
	return d.startClaude(ctx, w, "")
}

// resume starts a background session on the session the worker had before:
// `claude --bg --resume <session-id>`, with the same settings, model and
// MCP server. Claude keeps the transcript, so the conversation continues.
func (claudeLauncher) resume(ctx context.Context, d *Daemon, w *worker) error {
	if _, err := w.nativeSessionID("Claude session"); err != nil {
		return err
	}
	// The old MCP server is gone with the old process. Wait for the new one.
	d.mu.Lock()
	delete(d.mcpHello, w.nativeID)
	d.mu.Unlock()
	return d.startClaude(ctx, w, w.nativeID)
}

func (d *Daemon) startClaude(ctx context.Context, w *worker, resume string) error {
	// `claude --bg` runs the session in Claude Code's own background service,
	// so no OS wrapper can reach it: with the OS sandbox on, neither a start
	// nor a follow-up may run (docs/design/worker-os-sandbox.md).
	if _, err := d.osSandboxChoice(w.project, "claude", w.permissions, false); err != nil {
		return err
	}
	bin, err := d.harnessBinary("claude")
	if err != nil {
		return err
	}
	dir, err := d.workerDir(w)
	if err != nil {
		return err
	}
	d.wmu.Lock()
	worktree := w.worktree
	d.wmu.Unlock()
	if worktree != "" && filepath.Clean(w.path) == filepath.Clean(worktree) {
		if err := claudetrust.Set(worktree); err != nil {
			return fmt.Errorf("trust Claude worker directory: %w", err)
		}
	}
	// A worktree is a new folder for Claude Code, so the answer to "new MCP
	// server needs approval" is copied from the main checkout first. Without
	// it a background job waits on a prompt nobody can answer.
	d.wmu.Lock()
	mainPath, mcpChoice := w.mainPath, w.mcpServers
	d.wmu.Unlock()
	if worktree == "" {
		mainPath = ""
	}
	if _, err := d.prepareClaudeMCP(mainPath, w.path, mcpChoice); err != nil {
		return err
	}
	// Per worker settings, as a JSON string for --settings. They add to the
	// settings of the user and the project and replace nothing in them. The
	// commit trailer settings are also in the process environment; the settings
	// copy makes sure the worker's own shell commands see them too.
	// The commit settings and the tool environment (login PATH, caches, trust
	// store, ports) go in the process and in the settings the worker's shell reads.
	commitEnv := d.workerCommitEnv(w)
	if commitEnv == nil {
		commitEnv = map[string]string{}
	}
	for k, v := range d.workerToolEnv(w) {
		commitEnv[k] = v
	}
	startRef := protocol.NewID("start")
	settingsEnv := map[string]string{
		"AGENT_NET_SOCKET":  d.cfg.SocketPath,
		"AGENT_NET_WORKER":  w.id,
		protocol.StartIDEnv: startRef,
	}
	for k, v := range commitEnv {
		settingsEnv[k] = v
	}
	settings, _ := json.Marshal(d.claudeWorkerSettings(w, settingsEnv))
	// The MCP choice for the worktree's .mcp.json servers goes in the launch
	// settings too, not only in the file: a background job that misses the
	// file stops on the approval prompt (seen on 2026-11-08).
	launchSettings := claudeSettingsWithMCPAnswers(string(settings), w.path)
	// No flag that turns permission checks off (decision 0002, W6). The first
	// prompt is not an argument: the task arrives as a normal message.
	prevNative := resume
	if resume != "" {
		resume = d.claudeResumeTarget(w.id, resume, w.path)
	}
	spec := claudeBackground{Name: claudeWorkerName(w), Settings: launchSettings, Resume: resume, StartRef: startRef}
	// The agent-net MCP server of the worker is this daemon's own binary, so the
	// tools it offers (agent_handback) are those of this version. --mcp-config
	// takes the place of the server of the same name in the user's config, for
	// this session only (checked on Claude Code 2.1.312).
	if d.cfg.Exe != "" {
		mcp, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
			"agent-net": map[string]any{"command": d.cfg.Exe, "args": []string{"mcp"}}}})
		spec.Flags = []string{"--mcp-config", string(mcp)}
	}
	modelArgs, err := protocol.ParseModelSelection("claude", "", w.model, "").Arguments(nil)
	if err != nil {
		return err
	}
	spec.ModelArgs = modelArgs

	d.claudeStartMu.Lock()
	locked := true
	defer func() {
		if locked {
			d.claudeStartMu.Unlock()
		}
	}()
	launchedJob := ""
	sf, err := d.startBackground(ctx, bin, w.path, spec, filepath.Join(dir, "worker.log"), commitEnv, func(id string) {
		launchedJob = id
		d.wmu.Lock()
		w.ref = id
		d.wmu.Unlock()
	})
	if err != nil {
		claudeLauncher{}.stopID(d, launchedJob)
		var blocked *claudeMCPApprovalError
		if errors.As(err, &blocked) {
			blocked.Worker = true
		}
		return err
	}

	if sf.PID > 1 {
		d.attachWorkerProcess(w, sf.PID)
	}
	if resume != "" {
		d.noteClaudeResumeResult(w.id, resume, sf.SessionID, w.path)
		if sf.SessionID != prevNative {
			d.wmu.Lock()
			w.nativeID = sf.SessionID
			save := d.prepareWorkerSaveLocked(w)
			d.wmu.Unlock()
			save()
		}
	}
	if err := d.bindWorkerNative(w, sf.SessionID); err != nil {
		return err
	}
	d.claudeStartMu.Unlock()
	locked = false
	// Claude's background service started the session, so it is lowered here
	// and not at a spawn. The `claude --bg` command itself keeps its priority:
	// it may start that service, which the owner's sessions share.
	if sf.PID > 1 {
		lowprio.Lower(sf.PID)
		d.containWorker(w, sf.PID)
	}
	// The adapter discovers the session from the same file. Wait until the
	// daemon has it, with the worker flag, and the gateway has given it an ID.
	// The task is sent when the start returns, so the MCP server must be there
	// before: a turn that begins before Claude has connected its MCP servers
	// has no agent_handback (seen on Claude Code 2.1.312, where the first
	// message of a session started a turn at once, without the tools).
	err = d.waitWorkerReady(ctx, w, func() bool {
		return d.workerSessionIDOf(w) != "" && d.claudeMCPReady(w)
	}, func() error {
		if d.workerSessionIDOf(w) != "" {
			return errors.New("the agent-net MCP server did not start in the Claude session in time: the worker could not hand back")
		}
		return errors.New("the daemon did not see the Claude session in time: is the Claude adapter running on this machine?")
	}, errors.New("the Claude background session ended at start"))
	if err != nil {
		return err
	}
	d.workerSessionReady(w, d.workerSessionIDOf(w))
	return nil
}

// claudeWorkerSettings is the --settings JSON of a Claude worker: its identity
// in "env", and the write boundary of its permission level. Claude Code's
// settings reach a --bg session and add to the user's and project's files.
// blockWritesOutsideWorkingDirectories cannot be turned off by another
// settings source; the sandbox path lists merge with the owner's, so a folder
// the owner already granted there stays writable.
func (d *Daemon) claudeWorkerSettings(w *worker, env map[string]string) map[string]any {
	d.wmu.Lock()
	level, dir := protocol.WorkerPermissionsOrDefault(w.permissions), w.path
	d.wmu.Unlock()
	writes, readOnly := d.claudeWorkerWrites(w)
	var addDirs []string
	if tmp := d.workerTmpFor(w); tmp != "" && tmp != dir && slices.Contains(writes, tmp) {
		addDirs = []string{tmp}
	}
	return map[string]any{
		"crossSessionInbound": "accept",
		"attribution":         map[string]any{"commit": "", "pr": ""},
		"includeCoAuthoredBy": false,
		"env":                 env,
		"permissions":         claudeWorkerPermissions(level, dir, addDirs...),
		"sandbox":             claudeWorkerSandbox(level, dir, writes, readOnly, codexControlPaths(codexHome(d.cfg))),
	}
}

// claudeWorkerPermissions is the file-tool part of a worker's level.
//
// blockWritesOutsideWorkingDirectories refuses Write, Edit and NotebookEdit
// outside the session's working directories in every permission mode, and no
// allow rule lifts it (Claude Code 2.1.314). The working directories are the
// worker's own worktree and, when present, its temp folder (addDirs, via
// permissions.additionalDirectories). Using additionalDirectories in --settings
// instead of --add-dir keeps Claude Code from loading skills, commands or
// subagents from the shared temp folder.
//
// A sandboxed Bash command starts with no allowed host and nobody can answer
// its prompt in a background session, so the allow rule pre-allows every host
// for the sandbox (Claude Code 2.1.186).
//
// The git commands a worker needs to commit and merge in its own worktree are
// allowed here too, so a hand-back does not wait on a prompt. Generic -f and
// --force patterns are not denied because they matched harmless commands.
// Pushing stays denied, including with options before push (such as git -C or
// git -c): the daemon pushes the branch on hand-back. Deny rules win over
// allow rules in Claude Code. Rule patterns match the command text, so a
// non-push git call that names its folder first (git -C) gets a prompt, which
// nobody answers.
//
// mcp__agent-net__agent_handback is allowed so Claude Code's auto mode check
// cannot block a worker's final report. No other agent-net tool is on the
// allow list.
func claudeWorkerPermissions(level, dir string, addDirs ...string) map[string]any {
	perms := map[string]any{
		"blockWritesOutsideWorkingDirectories": true,
		"allow": []string{
			"WebFetch(domain:*)",
			"mcp__agent-net__agent_handback",
			"Bash(git add:*)",
			"Bash(git commit:*)",
			"Bash(git status:*)",
			"Bash(git diff:*)",
			"Bash(git log:*)",
			"Bash(git switch:*)",
			"Bash(git checkout -b:*)",
			"Bash(git rev-parse:*)",
			"Bash(git show:*)",
			"Bash(git stash:*)",
			"Bash(git merge:*)",
		},
		"deny": []string{
			"Bash(git push:*)",
			"Bash(git -* push *)",
			"Bash(git -* push)",
		},
	}
	if len(addDirs) > 0 {
		perms["additionalDirectories"] = addDirs
	}
	return perms
}

// claudeWorkerWrites is the write fence of a Claude worker (workerFence,
// decision 0197): its worktree and the folders every worker may write, and
// the git config and hooks that stay read-only inside them. The sandbox's own
// per-user temp folder is writable already.
func (d *Daemon) claudeWorkerWrites(w *worker) (writes, readOnly []string) {
	f := d.workerFence(context.Background(), w)
	return claudeUnique(append([]string{w.path}, f.Write...)), f.ReadOnly
}

func claudeUnique(paths []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// claudeWorkerSandbox is the Bash sandbox of a worker's level. It applies to
// the commands Claude runs, with everything they start, and not to Claude's
// own file tools (those are permissions rules). Missing sandbox dependencies
// make Claude Code warn and run the commands unsandboxed, so a machine without
// them still gets a worker with the file-tool boundary; a worker never starts
// with the file-tool boundary missing.
//
// It keeps one rule (decision 0197): writes only in the writes list, except in
// readOnly. Unix sockets (but see closed), local ports and, on macOS, every
// Mach service stay open, so daemon tests, Docker, dev servers and browsers
// work.
func claudeWorkerSandbox(level, dir string, writes, readOnly, closed []string) map[string]any {
	fs := map[string]any{"allowWrite": writes}
	if len(readOnly) > 0 {
		fs["denyWrite"] = readOnly
	}
	// Claude Code has no list of refused sockets. On Linux it mounts over a path
	// it may not read, which takes the socket away. On macOS the socket stays
	// reachable (docs/security.md). It cannot mount over a missing path.
	if closed = slices.DeleteFunc(closed, func(p string) bool { return !fileExists(p) }); len(closed) > 0 {
		fs["denyRead"] = closed
	}
	return map[string]any{
		"enabled":                  true,
		"allowUnsandboxedCommands": false,
		"filesystem":               fs,
		"network": map[string]any{
			"allowAllUnixSockets": true,
			"allowLocalBinding":   true,
			"allowMachLookup":     []string{"*"},
		},
	}
}

// claudeMCPReady tells whether the MCP server of the worker's session has said
// hello, and has had the settle time to finish its handshake with Claude.
func (d *Daemon) claudeMCPReady(w *worker) bool {
	d.wmu.Lock()
	native := w.nativeID
	d.wmu.Unlock()
	d.mu.Lock()
	at, ok := d.mcpHello[native]
	d.mu.Unlock()
	return ok && time.Since(at) >= d.workerSettings("").MCPSettle
}

// noteMCPHello records the first hello of the MCP server of a Claude session:
// the server starts with the session.
func (d *Daemon) noteMCPHello(native string) {
	d.mu.Lock()
	if _, ok := d.mcpHello[native]; !ok {
		d.mcpHello[native] = time.Now()
	}
	d.mu.Unlock()
}

func claudeWorkerName(w *worker) string {
	name := nameClean.ReplaceAllString(w.project, "-")
	if len(name) > 24 {
		name = name[:24]
	}
	return "worker-" + name + "-" + strings.TrimPrefix(w.id, "w_")
}

var nameClean = regexp.MustCompile(`[^A-Za-z0-9_.-]`)

// workerSessionIDOf returns the gateway ID of the worker's session once the
// daemon has registered it with the worker flag, or "".
func (d *Daemon) workerSessionIDOf(w *worker) string {
	d.wmu.Lock()
	harness, native, pid := w.harness, w.nativeID, w.pid
	d.wmu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if ls := d.sessions[key(harness, native)]; ls != nil && ls.info.Worker != nil && (harness != "claude" || pid <= 1 || ls.info.PID == pid) {
		return ls.sessionID
	}
	return ""
}

// stop is the polite end: `claude stop <id>`.
func (l claudeLauncher) stop(d *Daemon, w *worker) {
	d.wmu.Lock()
	id := w.ref
	d.wmu.Unlock()
	l.stopID(d, id)
}

func (claudeLauncher) stopID(d *Daemon, id string) {
	if id == "" {
		return
	}
	// Take the tree before `claude stop` removes the session file, then check
	// that it really went away.
	d.afterClaudeStop(id)
	bin, err := d.harnessBinary("claude")
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, bin, "stop", id).CombinedOutput(); err != nil {
		d.Logf("worker: claude stop %s: %v: %s", id, err, truncate(strings.TrimSpace(string(out)), 200))
	}
}

// stats reads the tokens and the model of the session from its transcript.
// Claude Code does not write a cost, so there is none.
func (claudeLauncher) stats(ctx context.Context, d *Daemon, w *worker) workerStats {
	if w.nativeID == "" {
		return workerStats{}
	}
	return claudeTranscriptStats(d.claudeProjectsDir(), w.nativeID)
}

// claudeProjectsDir is where Claude Code keeps the transcripts of its sessions.
func (d *Daemon) claudeProjectsDir() string {
	return filepath.Join(filepath.Dir(d.cfg.ClaudeSessionsDir), "projects")
}

// claudeTranscriptStats sums the usage of the assistant messages in the
// transcript ~/.claude/projects/<folder>/<session>.jsonl. The context is the
// usage of the last assistant message, and the limit comes from
// claudeContextLimit.
func claudeTranscriptStats(projectsDir, session string) workerStats {
	matches, _ := filepath.Glob(filepath.Join(projectsDir, "*", session+".jsonl"))
	if len(matches) == 0 {
		return workerStats{}
	}
	f, err := os.Open(matches[0])
	if err != nil {
		return workerStats{}
	}
	defer f.Close()
	type usage struct{ in, out, cr, cw float64 }
	byMsg := map[string]usage{} // a message is written once per content block: keep the last
	model := ""
	var last usage
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<16), 16<<20)
	n := 0
	for sc.Scan() {
		var line struct {
			Type    string `json:"type"`
			Message struct {
				ID    string `json:"id"`
				Model string `json:"model"`
				Usage struct {
					In  float64 `json:"input_tokens"`
					Out float64 `json:"output_tokens"`
					CR  float64 `json:"cache_read_input_tokens"`
					CW  float64 `json:"cache_creation_input_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(sc.Bytes(), &line) != nil || line.Type != "assistant" {
			continue
		}
		id := line.Message.ID
		if id == "" {
			n++
			id = "n" + strconv.Itoa(n)
		}
		u := line.Message.Usage
		byMsg[id] = usage{u.In, u.Out, u.CR, u.CW}
		last = byMsg[id]
		if line.Message.Model != "" && !strings.HasPrefix(line.Message.Model, "<") {
			model = line.Message.Model
		}
	}
	var t usage
	for _, u := range byMsg {
		t.in, t.out, t.cr, t.cw = t.in+u.in, t.out+u.out, t.cr+u.cr, t.cw+u.cw
	}
	st := workerStats{Tokens: tokenText(t.in, t.out, 0, t.cr, t.cw), Model: model,
		ContextTokens: int64(last.in + last.cr + last.cw), ContextLimit: protocol.DefaultContextLimit,
		TotalTokens: int64(t.in + t.out), Usage: protocol.RunTokens{In: t.in, Out: t.out, CacheRead: t.cr, CacheWrite: t.cw}}
	return st
}

var claudeDirBad = regexp.MustCompile(`[^A-Za-z0-9]`)

// ClaudeTranscriptDir is the folder Claude Code names after a working folder.
func ClaudeTranscriptDir(cwd string) string {
	return claudeDirBad.ReplaceAllString(cwd, "-")
}

// ClaudeTranscriptPath is the transcript of one Claude session. The folder
// name is derived from cwd; a session whose file moved is found by its name.
func ClaudeTranscriptPath(projectsDir, session, cwd string) string {
	if session == "" {
		return ""
	}
	name := session + ".jsonl"
	if cwd != "" {
		p := filepath.Join(projectsDir, ClaudeTranscriptDir(cwd), name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	matches, _ := filepath.Glob(filepath.Join(projectsDir, "*", name))
	if len(matches) > 0 {
		return matches[0]
	}
	return ""
}

// claudeTranscriptExists reports whether a non-empty transcript file exists
// for session in projectsDir.
func claudeTranscriptExists(projectsDir, session, cwd string) bool {
	p := ClaudeTranscriptPath(projectsDir, session, cwd)
	if p == "" {
		return false
	}
	fi, err := os.Stat(p)
	return err == nil && fi.Size() > 0
}

// claudeWorkerLastAssistant returns the text of the newest assistant message
// in the worker's transcript. The idle notice shows it as the last message,
// not a hand-back.
func (d *Daemon) claudeWorkerLastAssistant(native, cwd string) string {
	if native == "" {
		return ""
	}
	projectsDir := d.claudeProjectsDir()
	return claudeTranscriptLastAssistant(ClaudeTranscriptPath(projectsDir, native, cwd))
}

// claudeTranscriptLastAssistant returns the text of the newest assistant
// message in path, or "". It skips sidechains and synthetic placeholders, and
// reads only the tail of a long transcript.
func claudeTranscriptLastAssistant(path string) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return ""
	}
	size := fi.Size()
	start := int64(0)
	if size > claudeFailureMaxRead {
		start = size - claudeFailureMaxRead
	}
	if size <= start {
		return ""
	}
	buf := make([]byte, size-start)
	n, err := f.ReadAt(buf, start)
	if err != nil && err != io.EOF {
		return ""
	}
	buf = buf[:n]
	if start > 0 {
		// The first line may be partial: start at the next one.
		i := bytes.IndexByte(buf, '\n')
		if i < 0 {
			return ""
		}
		buf = buf[i+1:]
	}
	lines := bytes.Split(buf, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 || !bytes.Contains(line, []byte(`"assistant"`)) {
			continue
		}
		var e struct {
			Type        string `json:"type"`
			IsSidechain bool   `json:"isSidechain"`
			Message     struct {
				Model   string          `json:"model"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil || e.Type != "assistant" || e.IsSidechain {
			continue
		}
		if strings.HasPrefix(e.Message.Model, "<") {
			continue // a synthetic entry, such as Claude Code's "No response requested."
		}
		var text string
		if json.Unmarshal(e.Message.Content, &text) == nil {
			if strings.TrimSpace(text) != "" {
				return text
			}
			continue
		}
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(e.Message.Content, &blocks) != nil {
			continue
		}
		var parts []string
		for _, b := range blocks {
			if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	return ""
}

// failure reads the worker's transcript tail and reports whether the latest
// assistant entry is a synthetic error or API error.
func (claudeLauncher) failure(_ context.Context, d *Daemon, w *worker) (string, bool) {
	d.wmu.Lock()
	native, cwd, off := w.nativeID, w.path, w.claudeTranscriptOff
	d.wmu.Unlock()
	if native == "" {
		return "", false
	}
	projectsDir := d.claudeProjectsDir()
	path := ClaudeTranscriptPath(projectsDir, native, cwd)
	if path == "" {
		return "", false
	}
	msg, provider, newOff := claudeTranscriptFailureAt(path, off)
	if newOff != off {
		d.wmu.Lock()
		w.claudeTranscriptOff = newOff
		d.wmu.Unlock()
	}
	return msg, provider
}

const claudeFailureMaxRead = 8 << 20

// claudeTranscriptFailureAt reads new complete lines in path from fromOff and
// reports if the newest assistant entry is a synthetic error or API error.
func claudeTranscriptFailureAt(path string, fromOff int64) (msg string, provider bool, newOff int64) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", false, fromOff
	}
	size := fi.Size()
	if fromOff < 0 || size < fromOff {
		fromOff = 0
	}
	if size <= fromOff {
		return "", false, fromOff
	}
	readStart := fromOff
	if size-readStart > claudeFailureMaxRead {
		readStart = size - claudeFailureMaxRead
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false, fromOff
	}
	defer f.Close()

	buf := make([]byte, size-readStart)
	n, err := f.ReadAt(buf, readStart)
	if err != nil && err != io.EOF {
		return "", false, fromOff
	}
	buf = buf[:n]

	lastNl := bytes.LastIndexByte(buf, '\n')
	if lastNl < 0 {
		return "", false, fromOff
	}
	buf = buf[:lastNl+1]
	newOff = readStart + int64(lastNl) + 1

	lines := bytes.Split(buf, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 || !bytes.Contains(line, []byte(`"assistant"`)) {
			continue
		}
		var e struct {
			Type        string `json:"type"`
			Subtype     string `json:"subtype"`
			IsSidechain bool   `json:"isSidechain"`
			IsError     bool   `json:"isError"`
			IsAPIError  *bool  `json:"isApiErrorMessage"`
			Error       any    `json:"error"`
			Message     struct {
				Role       string          `json:"role"`
				Model      string          `json:"model"`
				StopReason string          `json:"stop_reason"`
				Content    json.RawMessage `json:"content"`
				Error      any             `json:"error"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil || e.Type != "assistant" || e.IsSidechain {
			continue
		}

		isSynthetic := strings.EqualFold(e.Message.Model, "<synthetic>") || (strings.HasPrefix(e.Message.Model, "<") && strings.Contains(e.Message.Model, "synthetic"))
		// Claude Code writes its API errors as synthetic entries with
		// isApiErrorMessage true. It also writes synthetic entries that are no
		// error, with isApiErrorMessage false: "No response requested." closes
		// a turn that was cut short, as when a worker stopped after its
		// hand-back is resumed by a follow-up.
		if isSynthetic && ((e.IsAPIError != nil && !*e.IsAPIError) || claudeSyntheticPlaceholder(e.Message.Content)) {
			isSynthetic = false
		}
		isError := isSynthetic || (e.IsAPIError != nil && *e.IsAPIError) || e.IsError || e.Subtype == "api_error" || e.Subtype == "error" || e.Message.StopReason == "error" || e.Error != nil || e.Message.Error != nil

		var text string
		if json.Unmarshal(e.Message.Content, &text) != nil {
			var blocks []struct {
				Type    string          `json:"type"`
				Text    string          `json:"text"`
				Content json.RawMessage `json:"content"`
				IsError bool            `json:"is_error"`
			}
			if json.Unmarshal(e.Message.Content, &blocks) == nil {
				for _, b := range blocks {
					if b.IsError || b.Type == "error" || b.Type == "api_error" {
						isError = true
					}
					if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
						if text != "" {
							text += " "
						}
						text += b.Text
					}
				}
			}
		}
		if text == "" {
			text = claudeExtractError(e.Error)
			if text == "" {
				text = claudeExtractError(e.Message.Error)
			}
		}

		if !isError {
			// A normal assistant reply: not a failure.
			return "", false, newOff
		}

		cleaned := cleanFailure(text)
		return cleaned, claudeProviderFailure(text), newOff
	}

	return "", false, newOff
}

// claudeSyntheticPlaceholder tells whether the content of a synthetic entry is
// Claude Code's placeholder for a turn with no answer (Claude Code 2.1.318).
func claudeSyntheticPlaceholder(content json.RawMessage) bool {
	const placeholder = "No response requested."
	var text string
	if json.Unmarshal(content, &text) == nil {
		return strings.TrimSpace(text) == placeholder
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &blocks) != nil || len(blocks) != 1 {
		return false
	}
	return blocks[0].Type == "text" && strings.TrimSpace(blocks[0].Text) == placeholder
}

func claudeExtractError(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	if m, ok := v.(map[string]any); ok {
		if msg, ok := m["message"].(string); ok {
			return msg
		}
		if errStr, ok := m["error"].(string); ok {
			return errStr
		}
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// claudeProviderFailure classifies provider errors: model not found or no access,
// auth (401/403), quota, rate limit or capacity (429, usage limit, rate limit,
// at capacity, overloaded), or other API errors.
func claudeProviderFailure(text string) bool { return providererr.Failure(text) }

// launchClaudeBackground is shared by workers, owner sessions and the CTO.
// The caller holds claudeStartMu until the session announces itself through
// agent-net mcp, cto-mcp, or a hook with spec.StartRef.
func (d *Daemon) launchClaudeBackground(ctx context.Context, bin, path string, spec claudeBackground, logPath string, extraEnv map[string]string, onJob func(string)) (claudeSessionFile, error) {
	resume := spec.Resume
	if spec.StartRef == "" {
		return claudeSessionFile{}, errors.New("claude launch requires a start_ref so the session can announce itself")
	}
	// Register before launching so an MCP hello or hook that arrives before
	// `claude --bg` finishes returning still claims this exact start.
	d.registerClaudeStart(spec.StartRef, path, resume, spec.CTO)
	defer d.forgetClaudeStart(spec.StartRef)

	env := os.Environ()
	if logPath == "" {
		filtered := env[:0]
		for _, item := range env {
			if !strings.HasPrefix(item, "AGENT_NET_WORKER=") && !strings.HasPrefix(item, "AGENT_NET_WORKER_") {
				filtered = append(filtered, item)
			}
		}
		env = filtered
	}
	// The worker's mouse tracking comes from the user's Claude settings, which
	// the daemon owns (decision 0128). The launch adds or drops nothing here.
	filtered := env[:0]
	for _, item := range env {
		k, _, _ := strings.Cut(item, "=")
		if (strings.HasPrefix(k, "GIT_CONFIG_") || strings.HasPrefix(k, "AGENT_NET_TRAILER_")) && len(extraEnv) > 0 {
			continue
		}
		filtered = append(filtered, item)
	}
	for _, key := range spec.DropEnv {
		filtered = withoutEnvKey(filtered, key)
	}
	out, id, err := runClaudeBackground(ctx, bin, path, spec, claudeLaunchEnv(workerEnv(filtered, extraEnv)))
	if logPath != "" {
		logf, lerr := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if lerr == nil {
			logf.Write(out)
			logf.Close()
		}
	}
	if err != nil {
		// A job that is up must be known to the caller, which stops it: the
		// session it left would register as a stray owner session.
		if id != "" && onJob != nil {
			onJob(id)
		}
		if claudeTrustPrompt(out) {
			return claudeSessionFile{}, fmt.Errorf("Claude Code does not trust %s", path)
		}
		if logPath == "" {
			// No log carries the output, so the error carries its first lines.
			if detail := claudeCTOErrorOutput(out); detail != "" {
				return claudeSessionFile{}, &claudeJobFailure{detail: detail, recoverable: resume != "" && recoverableClaudeResumeFailure("", detail)}
			}
		}
		return claudeSessionFile{}, fmt.Errorf("claude --bg failed: %v", err) // its output is added from the log
	}
	if id == "" {
		return claudeSessionFile{}, errors.New("claude --bg did not say the background session id")
	}
	d.setClaudeStartJob(spec.StartRef, id)
	if onJob != nil {
		onJob(id)
	}

	claimed := d.claudeStartClaimed(spec.StartRef)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-claimed:
			native, pid, ok := d.claudeStartResult(spec.StartRef)
			if !ok {
				return claudeSessionFile{}, fmt.Errorf("the Claude background session %s did not report a session ID", id)
			}
			return claudeSessionFile{PID: pid, SessionID: native, JobID: id, Kind: "bg", Cwd: path}, nil
		case <-ticker.C:
			// A job blocked on Claude Code's "new MCP server needs approval" prompt
			// never starts its MCP server and nobody can answer the prompt.
			if blocked := d.claudeJobMCPBlock(id, path); blocked != nil {
				return claudeSessionFile{}, blocked
			}
			// A job that ended before it announced itself never will.
			if status, detail := claudeBgJobState(d.cfg.ClaudeSessionsDir, id); claudeJobEnded(status) {
				(claudeLauncher{}).stopID(d, id)
				return claudeSessionFile{}, &claudeJobFailure{detail: detail, ended: true, recoverable: resume != "" && recoverableClaudeResumeFailure(status, detail)}
			}
		case <-ctx.Done():
			if blocked := d.claudeJobMCPBlock(id, path); blocked != nil {
				return claudeSessionFile{}, blocked
			}
			if d.claudeStartMCPSeen(spec.StartRef) {
				return claudeSessionFile{}, fmt.Errorf("Claude MCP connected for background session %s, but never reported a valid session ID: %w", id, ctx.Err())
			}
			if resume != "" {
				return claudeSessionFile{}, fmt.Errorf("the daemon did not receive registration for the Claude background session %s; retry the message or resume the conversation with `claude --resume %s`", id, resume)
			}
			return claudeSessionFile{}, fmt.Errorf("the daemon did not receive registration for the Claude background session %s; check Claude Code and retry the session start", id)
		}
	}
}
