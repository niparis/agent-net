package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// Cursor workers run the official cursor-agent CLI in headless print mode:
//
//	cursor-agent -p --output-format stream-json --force --trust --sandbox <disabled|enabled> [--model <id>] [--resume <conversation_id>] -- <prompt>
//
// Inside agent-net's OS wrapper (bwrap on Linux, sandbox-exec on macOS), the
// wrapper enforces the write fence (decision 0197), so cursor-agent runs with
// --sandbox disabled. When a project turns the OS wrapper off
// (workers.os_sandbox_off), cursor-agent runs with --sandbox enabled.
//
// Like Codex, cursor-agent needs no agent-net MCP tool registration: the
// process writes stdout and stderr directly to files in the worker folder,
// and the daemon reads stream-json events and plain refusal lines from those
// files. That lets cursor-agent survive a daemon restart and lets the next
// daemon pick up the running turn or a result written while it was down.
type cursorLauncher struct{}

type cursorUsage struct {
	InputTokens      float64 `json:"inputTokens"`
	OutputTokens     float64 `json:"outputTokens"`
	CacheReadTokens  float64 `json:"cacheReadTokens"`
	CacheWriteTokens float64 `json:"cacheWriteTokens"`
}

type cursorEvent struct {
	Type      string      `json:"type"`
	Subtype   string      `json:"subtype"`
	SessionID string      `json:"session_id"`
	IsError   bool        `json:"is_error"`
	Result    string      `json:"result"`
	Usage     cursorUsage `json:"usage"`
}

type cursorState struct {
	ConversationID string      `json:"conversation_id,omitempty"`
	Usage          cursorUsage `json:"usage"`
	// Turn checkpoint persisted so adoption can resume reading from the saved
	// byte offsets and send the turn's hand-back once.
	TurnID       string      `json:"turn_id,omitempty"`
	StdoutOffset int64       `json:"stdout_offset,omitempty"`
	StderrOffset int64       `json:"stderr_offset,omitempty"`
	From         string      `json:"from,omitempty"`
	MsgID        string      `json:"msg_id,omitempty"`
	Running      bool        `json:"running,omitempty"`
	Finishing    bool        `json:"finishing,omitempty"`
	Completed    bool        `json:"completed,omitempty"`
	Failure      string      `json:"failure,omitempty"`
	Refused      bool        `json:"refused,omitempty"`
	Result       cursorEvent `json:"result,omitempty"`
	HandedBack   bool        `json:"handed_back,omitempty"`
}

type cursorConn struct {
	d *Daemon
	w *worker

	saveMu         sync.Mutex
	mu             sync.Mutex
	buffer         []byte
	conversationID string
	usage          cursorUsage
	turnID         string
	stdoutOffset   int64
	stderrOffset   int64
	from           string
	msgID          string
	running        bool
	finishing      bool
	completed      bool
	failure        string
	// refused is set when cursor-agent refused the model: its plain line, not a
	// stream event, says so. The failure is then a model failure (provider).
	refused    bool
	result     cursorEvent
	handedBack bool
}

// cursorWorkerArgs builds the command line for one headless cursor-agent turn.
// wrapped tells whether agent-net's OS sandbox wrapper encloses the process.
func cursorWorkerArgs(modelArgs []string, wrapped bool, native, prompt string) []string {
	args := []string{"-p", "--output-format", "stream-json", "--force", "--trust"}
	if wrapped {
		args = append(args, "--sandbox", "disabled")
	} else {
		args = append(args, "--sandbox", "enabled")
	}
	args = append(args, modelArgs...)
	if native != "" {
		args = append(args, "--resume", native)
	}
	return append(args, "--", prompt)
}

func parseCursorStreamEvent(line []byte) (cursorEvent, bool) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return cursorEvent{}, false
	}
	var ev cursorEvent
	if err := json.Unmarshal(line, &ev); err != nil || ev.Type == "" {
		return cursorEvent{}, false
	}
	return ev, true
}

func cursorStatePath(dir string) string {
	return filepath.Join(dir, "cursor-state.json")
}

func cursorEventsPath(dir string) string {
	return filepath.Join(dir, "cursor-events.jsonl")
}

func cursorStderrPath(dir string) string {
	return filepath.Join(dir, "cursor-stderr.log")
}

func loadCursorState(dir string) (cursorState, bool) {
	b, err := os.ReadFile(cursorStatePath(dir))
	if err != nil {
		return cursorState{}, false
	}
	var s cursorState
	if err := json.Unmarshal(b, &s); err != nil {
		return cursorState{}, false
	}
	return s, true
}

func cursorTurnRecoverable(dir string) bool {
	s, ok := loadCursorState(dir)
	return ok && s.Finishing && !s.HandedBack
}

func saveCursorState(dir string, s cursorState) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp := cursorStatePath(dir) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, cursorStatePath(dir))
}

func (c *cursorConn) stateLocked() cursorState {
	return cursorState{
		ConversationID: c.conversationID,
		Usage:          c.usage,
		TurnID:         c.turnID,
		StdoutOffset:   c.stdoutOffset,
		StderrOffset:   c.stderrOffset,
		From:           c.from,
		MsgID:          c.msgID,
		Running:        c.running,
		Finishing:      c.finishing,
		Completed:      c.completed,
		Failure:        c.failure,
		Refused:        c.refused,
		Result:         c.result,
		HandedBack:     c.handedBack,
	}
}

func (c *cursorConn) saveState(state cursorState) error {
	c.d.wmu.Lock()
	dir := c.w.dir
	c.d.wmu.Unlock()
	if dir == "" {
		return nil
	}
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	return saveCursorState(dir, state)
}

func cursorPIDAlive(w *worker) bool {
	if w.pid == 0 {
		return false
	}
	tok, alive := procToken(w.pid)
	return alive && (w.token == "" || tok == w.token)
}

func (cursorLauncher) start(ctx context.Context, d *Daemon, w *worker) error {
	if _, err := d.harnessBinary("cursor"); err != nil {
		return err
	}
	dir, err := d.workerDir(w)
	if err != nil {
		return err
	}
	st, _ := loadCursorState(dir)
	c := &cursorConn{d: d, w: w, conversationID: st.ConversationID, usage: st.Usage}
	d.wmu.Lock()
	w.cursor = c
	d.wmu.Unlock()
	return d.registerCursorSessionState(ctx, w, "idle", true)
}

func (cursorLauncher) resume(ctx context.Context, d *Daemon, w *worker) error {
	native, err := w.nativeSessionID("Cursor conversation")
	if err != nil {
		return err
	}
	dir, err := d.workerDir(w)
	if err != nil {
		return err
	}
	st, _ := loadCursorState(dir)
	if st.ConversationID == "" {
		st.ConversationID = native
	}
	c := &cursorConn{d: d, w: w, conversationID: st.ConversationID, usage: st.Usage}
	d.wmu.Lock()
	w.cursor = c
	d.wmu.Unlock()
	return d.registerCursorSessionState(ctx, w, "idle", true)
}

func (cursorLauncher) adopt(ctx context.Context, d *Daemon, w *worker) error {
	dir, err := d.workerDir(w)
	if err != nil {
		return err
	}
	st, _ := loadCursorState(dir)
	if st.ConversationID != "" {
		if err := d.bindWorkerNative(w, st.ConversationID); err != nil {
			d.Logf("worker %s: bind cursor conversation %s: %v", w.id, st.ConversationID, err)
		}
	}
	c := &cursorConn{
		d:              d,
		w:              w,
		conversationID: st.ConversationID,
		usage:          st.Usage,
		turnID:         st.TurnID,
		stdoutOffset:   st.StdoutOffset,
		stderrOffset:   st.StderrOffset,
		from:           st.From,
		msgID:          st.MsgID,
		running:        st.Running,
		finishing:      st.Finishing,
		completed:      st.Completed,
		failure:        st.Failure,
		refused:        st.Refused,
		result:         st.Result,
		handedBack:     st.HandedBack,
	}
	d.wmu.Lock()
	doneStatus := w.doneStatus
	w.cursor = c
	activeTurn := st.Finishing && !st.HandedBack && doneStatus == ""
	alive := activeTurn && cursorPIDAlive(w)
	w.turnActive = alive && !st.Completed
	w.turnAwaitingStart = false
	d.wmu.Unlock()

	status := "idle"
	if alive && !st.Completed {
		status = "busy"
	}
	if err := d.registerCursorSessionState(ctx, w, status, false); err != nil {
		return err
	}
	if activeTurn {
		d.startCursorStream(c, nil)
	}
	return nil
}

func (d *Daemon) registerCursorSession(ctx context.Context, w *worker) error {
	return d.registerCursorSessionState(ctx, w, "idle", true)
}

func (d *Daemon) registerCursorSessionState(ctx context.Context, w *worker, status string, wait bool) error {
	d.wmu.Lock()
	model, path, pid, id := w.model, w.path, w.pid, w.id
	d.wmu.Unlock()
	// Keep the gateway session's NativeID anchored to the stable worker ID so
	// learning the real cursor-agent conversation ID from the first stream does
	// not mint a second gateway session on resume. The real conversation ID is
	// stored in w.nativeID and cursor-state.json for --resume.
	info := protocol.SessionInfo{
		Harness:  "cursor",
		NativeID: id,
		PID:      pid,
		Cwd:      path,
		Status:   status,
		Delivery: "stream-json",
		Mode:     protocol.ModeBackground,
		Model:    protocol.CleanModel(model),
		Repo:     d.repo.Refresh(path),
		Worker:   d.workerInfo(w),
	}
	return d.registerWorkerSession(ctx, w, info, wait)
}

func (c *cursorConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	c.buffer = append(c.buffer, p...)
	var lines [][]byte
	for {
		i := bytes.IndexByte(c.buffer, '\n')
		if i < 0 {
			break
		}
		line := make([]byte, i)
		copy(line, c.buffer[:i])
		lines = append(lines, line)
		c.buffer = c.buffer[i+1:]
	}
	tooLarge := len(c.buffer) > cursorStdoutLineMax
	if tooLarge {
		c.failure = "cursor-agent emitted a stream event larger than 16 MiB"
		c.buffer = nil
	}
	c.mu.Unlock()
	for _, line := range lines {
		c.event(line)
	}
	return len(p), nil
}

func (c *cursorConn) flush() {
	c.mu.Lock()
	if len(c.buffer) == 0 {
		c.mu.Unlock()
		return
	}
	line := make([]byte, len(c.buffer))
	copy(line, c.buffer)
	c.buffer = nil
	c.mu.Unlock()
	c.event(line)
}

// cursorStdoutLineMax bounds a single stdout stream event line.
const cursorStdoutLineMax = 16 << 20

// cursorStderrLineMax bounds a stderr line the daemon reads. A refused model is
// one short line, so a longer one is dropped and cannot grow the buffer.
const cursorStderrLineMax = 64 << 10

// cursorStderr reads cursor-agent's stderr, line by line. cursor-agent prints a
// refused model there, as one plain line. It has a buffer of its own, so a
// stderr line never splits a stream event on stdout.
type cursorStderr struct {
	c   *cursorConn
	mu  sync.Mutex
	buf []byte
}

func (s *cursorStderr) Write(p []byte) (int, error) {
	s.mu.Lock()
	s.buf = append(s.buf, p...)
	var lines [][]byte
	for {
		i := bytes.IndexByte(s.buf, '\n')
		if i < 0 {
			break
		}
		if i <= cursorStderrLineMax {
			lines = append(lines, append([]byte(nil), s.buf[:i]...))
		}
		s.buf = s.buf[i+1:]
	}
	if len(s.buf) > cursorStderrLineMax {
		s.buf = nil
	}
	s.mu.Unlock()
	for _, line := range lines {
		s.c.plainLine(line)
	}
	return len(p), nil
}

// flush reads the last stderr line when the process ended without a newline.
func (s *cursorStderr) flush() {
	s.mu.Lock()
	line := s.buf
	s.buf = nil
	s.mu.Unlock()
	if len(line) > 0 {
		s.c.plainLine(line)
	}
}

func (c *cursorConn) event(line []byte) {
	c.eventAt(line, -1)
}

func (c *cursorConn) eventAt(line []byte, offset int64) {
	ev, ok := parseCursorStreamEvent(line)
	if !ok {
		c.plainLineAt(line, false, offset)
		return
	}
	d, w := c.d, c.w
	if ev.SessionID != "" {
		c.recordConversationID(ev.SessionID)
	}
	switch ev.Type {
	case "assistant", "tool_call", "thinking":
		if offset >= 0 {
			c.mu.Lock()
			c.stdoutOffset = offset
			c.mu.Unlock()
		}
		d.wmu.Lock()
		w.turnAwaitingStart = false
		d.wmu.Unlock()
		d.keepWorkerActive(w, time.Now())
		d.setWorkerStatus(w, "busy")
	case "result":
		c.mu.Lock()
		if offset >= 0 {
			c.stdoutOffset = offset
		}
		c.usage.InputTokens += ev.Usage.InputTokens
		c.usage.OutputTokens += ev.Usage.OutputTokens
		c.usage.CacheReadTokens += ev.Usage.CacheReadTokens
		c.usage.CacheWriteTokens += ev.Usage.CacheWriteTokens
		c.result = ev
		c.completed = true
		if ev.IsError || (ev.Subtype != "" && ev.Subtype != "success") {
			detail := ev.Result
			if strings.TrimSpace(detail) == "" {
				detail = ev.Subtype
			}
			if strings.TrimSpace(detail) == "" {
				detail = "error"
			}
			c.failure = cleanFailure("cursor-agent result: " + detail)
		}
		state := c.stateLocked()
		usage := c.usage
		c.mu.Unlock()
		d.wmu.Lock()
		model := w.model
		d.wmu.Unlock()
		_ = c.saveState(state)
		d.noteWorkerUsage(w, cursorStats(usage, model))
	default:
		if offset >= 0 {
			c.mu.Lock()
			c.stdoutOffset = offset
			c.mu.Unlock()
		}
	}
}

// plainLine reads a line that is not a stream event, on stdout or on stderr.
// cursor-agent prints a refused model as one such line and then gives no result
// event. The line is the run's failure, so the daemon acts on it as soon as it
// arrives. It does not wait for the process to end.
func (c *cursorConn) plainLine(line []byte) {
	c.plainLineAt(line, false, -1)
}

func (c *cursorConn) plainLineAt(line []byte, isStderr bool, offset int64) {
	text := strings.TrimSpace(string(line))
	refusal := protocol.ModelUnavailable(text)
	var state cursorState
	save := false
	c.mu.Lock()
	if offset >= 0 {
		if isStderr {
			c.stderrOffset = offset
		} else {
			c.stdoutOffset = offset
		}
	}
	// A turn that has its result was not refused. A helper that outlives the
	// result can still print to stderr, and that text must not fail the turn.
	if refusal && !c.completed {
		if c.failure == "" {
			c.failure = cleanFailure(text)
		}
		c.refused = true
		if c.d != nil && c.w != nil {
			state = c.stateLocked()
			save = true
		}
	}
	c.mu.Unlock()
	if save {
		_ = c.saveState(state)
	}
}

func (c *cursorConn) recordConversationID(sid string) {
	d, w := c.d, c.w
	c.mu.Lock()
	if c.conversationID == sid {
		c.mu.Unlock()
		return
	}
	c.conversationID = sid
	state := c.stateLocked()
	c.mu.Unlock()

	d.wmu.Lock()
	id, oldNative := w.id, w.nativeID
	d.wmu.Unlock()
	_ = c.saveState(state)
	if oldNative == "" {
		if err := d.bindWorkerNative(w, sid); err != nil {
			d.Logf("worker %s: bind cursor conversation %s: %v", id, sid, err)
			return
		}
	}
}

func cursorStats(u cursorUsage, model string) workerStats {
	return workerStats{
		Tokens:      tokenText(u.InputTokens, u.OutputTokens, 0, u.CacheReadTokens, u.CacheWriteTokens),
		TotalTokens: int64(u.InputTokens + u.OutputTokens),
		Model:       model,
		Usage: protocol.RunTokens{
			In:         u.InputTokens,
			Out:        u.OutputTokens,
			CacheRead:  u.CacheReadTokens,
			CacheWrite: u.CacheWriteTokens,
		},
	}
}

func (cursorLauncher) stats(_ context.Context, d *Daemon, w *worker) workerStats {
	d.wmu.Lock()
	c, model := w.cursor, w.model
	d.wmu.Unlock()
	if c == nil {
		return workerStats{}
	}
	c.mu.Lock()
	u := c.usage
	c.mu.Unlock()
	return cursorStats(u, model)
}

func cursorTurnFinished(d *Daemon, w *worker) bool {
	d.wmu.Lock()
	c := w.cursor
	d.wmu.Unlock()
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.finishing || (c.completed && c.failure == "")
}

// failure returns the run's failure. The second value is true when cursor-agent
// refused the model: a provider failure, which the daemon can move to the next
// model.
func (cursorLauncher) failure(_ context.Context, d *Daemon, w *worker) (string, bool) {
	d.wmu.Lock()
	c := w.cursor
	d.wmu.Unlock()
	if c == nil {
		return "", false
	}
	c.mu.Lock()
	failure, refused := c.failure, c.refused
	c.mu.Unlock()
	return failure, refused
}

func (cursorLauncher) stop(d *Daemon, w *worker) {
	// cursor-agent runs one turn per process; endWorker kills its process group.
}

func (cursorLauncher) end(d *Daemon, w *worker) {
	d.wmu.Lock()
	native, id, runGen := w.nativeID, w.id, w.runGeneration
	d.wmu.Unlock()
	sid := ""
	d.mu.Lock()
	for _, k := range []string{native, id} {
		if k == "" {
			continue
		}
		if ls := d.sessions[key("cursor", k)]; ls != nil && ls.owned {
			if ls.info.Worker != nil && ls.info.Worker.RunGeneration != runGen {
				continue
			}
			delete(d.sessions, key("cursor", k))
			if sid == "" {
				sid = ls.sessionID
			}
		}
	}
	d.mu.Unlock()
	if sid != "" {
		d.removeSession(protocol.SessionRemove{SessionID: sid}, "")
	}
}

func (d *Daemon) deliverCursor(ctx context.Context, w *worker, m protocol.Message) Result {
	w.cursorMu.Lock()
	defer w.cursorMu.Unlock()

	d.wmu.Lock()
	ending := w.stopping || w.doneStatus != "" || d.workers[w.id] != w
	owner, model, native, wrapped, c := w.owner, w.model, w.nativeID, protocol.OSSandboxWrapper(w.osSandbox) != "", w.cursor
	d.wmu.Unlock()
	if ending {
		return Result{Detail: "the cursor worker is ending"}
	}
	if c == nil {
		return Result{Detail: "the cursor worker is not connected"}
	}
	person := m.FromHarness == protocol.OwnerHarness
	automatic := m.From == "agent-net" && protocol.IsWorkerTask(m)
	if m.From != owner && !person && !automatic {
		return Result{Detail: "a cursor worker takes messages from the session that started it, and from the person at the machine, not from other agents"}
	}

	dir, err := d.workerDir(w)
	if err != nil {
		return Result{Detail: "cursor-agent start: " + err.Error()}
	}
	bin, err := d.harnessBinary("cursor")
	if err != nil {
		return Result{Detail: err.Error()}
	}
	selection := protocol.ParseModelSelection("cursor", "", model, "")
	modelArgs, err := selection.Arguments(nil)
	if err != nil {
		return Result{Detail: err.Error()}
	}
	from := m.From
	if automatic {
		from = owner
	}
	text := codexWorkerText(m)
	args := cursorWorkerArgs(modelArgs, wrapped, native, text)
	env := d.workerGitEnv(w, os.Environ(), map[string]string{
		"AGENT_NET_WORKER": w.id,
		"AGENT_NET_SOCKET": d.cfg.SocketPath,
	})

	c.mu.Lock()
	if c.running {
		c.mu.Unlock()
		return Result{Detail: "the cursor worker is already running a turn"}
	}
	c.turnID = protocol.NewID("t")
	c.stdoutOffset = 0
	c.stderrOffset = 0
	c.from = from
	c.msgID = m.ID
	c.running = true
	c.finishing = true
	c.completed = false
	c.failure = ""
	c.refused = false
	c.result = cursorEvent{}
	c.handedBack = false
	c.buffer = nil
	initState := c.stateLocked()
	c.mu.Unlock()

	resetTurn := func(failure string) {
		c.mu.Lock()
		c.running = false
		c.finishing = false
		if failure != "" {
			c.failure = failure
		}
		state := c.stateLocked()
		c.mu.Unlock()
		_ = c.saveState(state)
	}

	outFile, err := os.OpenFile(cursorEventsPath(dir), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		resetTurn(cleanFailure("cursor-agent start: " + err.Error()))
		return Result{Detail: "cursor-agent start: " + err.Error()}
	}
	errFile, err := os.OpenFile(cursorStderrPath(dir), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		outFile.Close()
		resetTurn(cleanFailure("cursor-agent start: " + err.Error()))
		return Result{Detail: "cursor-agent start: " + err.Error()}
	}
	if err := c.saveState(initState); err != nil {
		outFile.Close()
		errFile.Close()
		resetTurn(cleanFailure("cursor-agent start: " + err.Error()))
		return Result{Detail: "cursor-agent start: " + err.Error()}
	}

	d.resetIdleNotice(w)
	d.setWorkerStatus(w, "busy")
	// stdout and stderr go straight to files so the child never hits a closed
	// daemon pipe on restart, and lingering children never block Wait.
	streams := workerStreams{stdout: outFile, stderr: errFile}
	spawnErr := d.spawnWorkerStreams(w, bin, args, env, nil, streams)
	outFile.Close()
	errFile.Close()
	if spawnErr != nil {
		resetTurn(cleanFailure("cursor-agent start: " + spawnErr.Error()))
		d.setWorkerStatus(w, "idle")
		return Result{Detail: "cursor-agent start: " + spawnErr.Error()}
	}
	d.wmu.Lock()
	exited := w.exited
	d.wmu.Unlock()
	d.startCursorStream(c, exited)
	return Result{Delivered: true}
}

type cursorFileTail struct {
	path      string
	file      *os.File
	reader    *bufio.Reader
	offset    int64
	lineBytes int64
	partial   []byte
	maxLine   int
	drop      bool
	onLine    func(line []byte, offset int64)
}

func openCursorFileTail(path string, offset int64, maxLine int, onLine func(line []byte, offset int64)) *cursorFileTail {
	t := &cursorFileTail{path: path, offset: offset, maxLine: maxLine, onLine: onLine}
	t.tryOpen()
	return t
}

func (t *cursorFileTail) tryOpen() bool {
	if t.file != nil {
		return true
	}
	f, err := os.Open(t.path)
	if err != nil {
		return false
	}
	if t.offset > 0 {
		_, _ = f.Seek(t.offset, io.SeekStart)
	}
	t.file = f
	t.reader = bufio.NewReader(f)
	return true
}

func (t *cursorFileTail) close() {
	if t.file != nil {
		t.file.Close()
		t.file = nil
		t.reader = nil
	}
}

// drain reads all currently available complete lines from the file.
func (t *cursorFileTail) drain() {
	if !t.tryOpen() {
		return
	}
	for {
		chunk, err := t.reader.ReadBytes('\n')
		if len(chunk) > 0 {
			t.lineBytes += int64(len(chunk))
			if !t.drop {
				t.partial = append(t.partial, chunk...)
				if len(t.partial) > t.maxLine && t.partial[len(t.partial)-1] != '\n' {
					t.partial = nil
					t.drop = true
				}
			}
			if chunk[len(chunk)-1] == '\n' {
				t.offset += t.lineBytes
				t.lineBytes = 0
				if t.drop {
					t.drop = false
				} else if len(t.partial) > 0 {
					line := t.partial[:len(t.partial)-1]
					t.partial = nil
					if len(line) <= t.maxLine {
						t.onLine(line, t.offset)
					}
				}
				continue
			}
		}
		if err != nil {
			return
		}
	}
}

// flush delivers a trailing partial line when the process has exited without a newline.
func (t *cursorFileTail) flush() {
	if t.lineBytes > 0 {
		t.offset += t.lineBytes
		t.lineBytes = 0
	}
	if t.drop || len(t.partial) == 0 {
		t.partial = nil
		t.drop = false
		return
	}
	line := t.partial
	t.partial = nil
	if len(line) <= t.maxLine {
		t.onLine(line, t.offset)
	}
}

func (d *Daemon) startCursorStream(c *cursorConn, exited <-chan struct{}) {
	ctx := d.streamCtx()
	c.mu.Lock()
	outOff, errOff := c.stdoutOffset, c.stderrOffset
	from, msgID := c.from, c.msgID
	c.mu.Unlock()
	d.wmu.Lock()
	dir := c.w.dir
	if from == "" {
		from = c.w.owner
	}
	if msgID == "" {
		msgID = c.w.taskMsg
	}
	d.wmu.Unlock()

	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		stdoutTail := openCursorFileTail(cursorEventsPath(dir), outOff, cursorStdoutLineMax, func(line []byte, offset int64) {
			c.eventAt(line, offset)
		})
		defer stdoutTail.close()
		stderrTail := openCursorFileTail(cursorStderrPath(dir), errOff, cursorStderrLineMax, func(line []byte, offset int64) {
			c.plainLineAt(line, true, offset)
		})
		defer stderrTail.close()

		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			stdoutTail.drain()
			stderrTail.drain()
			ended := false
			if exited != nil {
				select {
				case <-exited:
					ended = true
				default:
				}
			} else {
				d.wmu.Lock()
				pid, token := c.w.pid, c.w.token
				d.wmu.Unlock()
				tok, alive := procToken(pid)
				ended = !alive || (token != "" && tok != token)
			}
			if ended {
				// Re-read after observing exit so the final write before exit is
				// never missed, draining stdout before stderr so a post-result
				// stderr line sees completed=true.
				stdoutTail.drain()
				stdoutTail.flush()
				stderrTail.drain()
				stderrTail.flush()
				if ctx.Err() != nil {
					return
				}
				d.finishCursorTurn(ctx, c.w, c, from, msgID)
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
}

// waitForLinkOrStop waits until the gateway link is up, returning false if the
// daemon or worker begins stopping first.
func (d *Daemon) waitForLinkOrStop(ctx context.Context, w *worker) bool {
	ended := d.workerEnded(w)
	for {
		d.mu.Lock()
		if d.lk != nil {
			d.mu.Unlock()
			return true
		}
		changed := d.linkChanged
		d.mu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-ended:
			return false
		case <-changed:
		}
	}
}

func (d *Daemon) cursorLogTail(w *worker) string {
	d.wmu.Lock()
	dir := w.dir
	d.wmu.Unlock()
	if dir != "" {
		if tail := cursorFileTailText(cursorStderrPath(dir)); tail != "" {
			return tail
		}
		if tail := cursorFileTailText(cursorEventsPath(dir)); tail != "" {
			return tail
		}
	}
	return d.workerLogTail(w)
}

func cursorFileTailText(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var kept []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		var ev cursorEvent
		if line == "" || (json.Unmarshal([]byte(line), &ev) == nil && ev.Type != "") {
			continue
		}
		kept = append(kept, line)
	}
	s := strings.Join(kept, " ")
	if len(s) > 400 {
		s = "..." + s[len(s)-400:]
	}
	return strings.Join(strings.Fields(s), " ")
}

func (d *Daemon) finishCursorTurn(ctx context.Context, w *worker, c *cursorConn, from, msgID string) {
	if !d.waitForLinkOrStop(ctx, w) {
		return
	}
	d.wmu.Lock()
	stopping := w.stopping || w.doneStatus != ""
	d.wmu.Unlock()
	c.mu.Lock()
	completed, failure, res, refused, handedBack := c.completed, c.failure, c.result, c.refused, c.handedBack
	c.running = false
	state := c.stateLocked()
	c.mu.Unlock()
	if stopping || handedBack {
		return
	}
	_ = c.saveState(state)
	// A refused model is a model failure, not a hand-back. The failure path
	// moves the start to the next model, or ends the worker with the refusal.
	// The tick may have reached the same decision first; the failure path
	// returns at once when it has.
	if refused && d.endFailedWorker(ctx, w) {
		return
	}
	d.setWorkerStatus(w, "idle")

	status, report := protocol.StatusDone, res.Result
	var complete *bool
	switch {
	case failure != "":
		status = protocol.StatusFailed
		report = failure
	case !completed:
		status = protocol.StatusFailed
		tail := d.cursorLogTail(w)
		if tail != "" {
			report = cleanFailure("cursor-agent exited without a result: " + tail)
		} else {
			report = "cursor-agent exited without a result."
		}
	case strings.TrimSpace(report) == "":
		report = "(cursor-agent ended the turn with no message.)"
	default:
		if v, ok := codexReportComplete(report); ok {
			complete = &v
		}
	}
	req := protocol.WorkerHandbackRequest{Report: report, Status: status, Complete: complete}
	if _, err := d.handbackToNote(ctx, w, req, from, msgID, "", true, nil); err != nil {
		d.Logf("worker %s: cursor hand-back: %v", w.id, err)
		if ctx.Err() != nil || errors.Is(err, errHandbackDeferred) {
			// Leave finishing=true and handedBack=false so the next adoption retries.
			return
		}
		c.mu.Lock()
		c.finishing = false
		state := c.stateLocked()
		c.mu.Unlock()
		_ = c.saveState(state)
		d.wmu.Lock()
		w.failure = cleanFailure(err.Error())
		d.wmu.Unlock()
		d.endWorker(w, protocol.StopRunFailed)
		return
	}
	c.mu.Lock()
	c.finishing = false
	c.handedBack = true
	state = c.stateLocked()
	c.mu.Unlock()
	_ = c.saveState(state)
}
