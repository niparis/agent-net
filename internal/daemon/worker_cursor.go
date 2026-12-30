package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
// daemon reads its stream-json output for the conversation id (session_id),
// progress events and the final result event, turns that final result into a
// hand-back, and resumes follow-ups with --resume <conversation_id>.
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
}

type cursorConn struct {
	d *Daemon
	w *worker

	mu             sync.Mutex
	buffer         []byte
	conversationID string
	usage          cursorUsage
	running        bool
	finishing      bool
	completed      bool
	failure        string
	// refused is set when cursor-agent refused the model: its plain line, not a
	// stream event, says so. The failure is then a model failure (provider).
	refused bool
	result  cursorEvent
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

func loadCursorState(dir string) cursorState {
	b, err := os.ReadFile(cursorStatePath(dir))
	if err != nil {
		return cursorState{}
	}
	var s cursorState
	_ = json.Unmarshal(b, &s)
	return s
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

func (cursorLauncher) start(ctx context.Context, d *Daemon, w *worker) error {
	if _, err := d.harnessBinary("cursor"); err != nil {
		return err
	}
	dir, err := d.workerDir(w)
	if err != nil {
		return err
	}
	st := loadCursorState(dir)
	c := &cursorConn{d: d, w: w, conversationID: st.ConversationID, usage: st.Usage}
	d.wmu.Lock()
	w.cursor = c
	d.wmu.Unlock()
	return d.registerCursorSession(ctx, w)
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
	st := loadCursorState(dir)
	if st.ConversationID == "" {
		st.ConversationID = native
	}
	c := &cursorConn{d: d, w: w, conversationID: st.ConversationID, usage: st.Usage}
	d.wmu.Lock()
	w.cursor = c
	d.wmu.Unlock()
	return d.registerCursorSession(ctx, w)
}

func (d *Daemon) registerCursorSession(ctx context.Context, w *worker) error {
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
		Status:   "idle",
		Delivery: "stream-json",
		Mode:     protocol.ModeBackground,
		Model:    protocol.CleanModel(model),
		Repo:     d.repo.Refresh(path),
		Worker:   d.workerInfo(w),
	}
	return d.registerWorkerSession(ctx, w, info, true)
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
	tooLarge := len(c.buffer) > 16<<20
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

// cursorLingerDelay bounds the wait, after cursor-agent exits, for a child that
// still holds its stdout or stderr open. cursor-agent leaves such a helper
// running. The run's output is written before the process exits, so the wait
// only has to drain what is already in the pipes. The helper must not hold the
// hand-back: with no bound, Wait waits for the helper, which can take minutes.
const cursorLingerDelay = 5 * time.Second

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
	ev, ok := parseCursorStreamEvent(line)
	if !ok {
		c.plainLine(line)
		return
	}
	d, w := c.d, c.w
	if ev.SessionID != "" {
		c.recordConversationID(ev.SessionID)
	}
	switch ev.Type {
	case "assistant", "tool_call", "thinking":
		d.wmu.Lock()
		w.turnAwaitingStart = false
		d.wmu.Unlock()
		d.keepWorkerActive(w, time.Now())
		d.setWorkerStatus(w, "busy")
	case "result":
		c.mu.Lock()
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
		state := cursorState{ConversationID: c.conversationID, Usage: c.usage}
		usage := c.usage
		c.mu.Unlock()
		d.wmu.Lock()
		dir, model := w.dir, w.model
		d.wmu.Unlock()
		if dir != "" {
			_ = saveCursorState(dir, state)
		}
		d.noteWorkerUsage(w, cursorStats(usage, model))
	}
}

// plainLine reads a line that is not a stream event, on stdout or on stderr.
// cursor-agent prints a refused model as one such line and then gives no result
// event. The line is the run's failure, so the daemon acts on it as soon as it
// arrives. It does not wait for the process to end.
func (c *cursorConn) plainLine(line []byte) {
	text := strings.TrimSpace(string(line))
	if !protocol.ModelUnavailable(text) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// A turn that has its result was not refused. A helper that outlives the
	// result can still print to stderr, and that text must not fail the turn.
	if c.completed {
		return
	}
	if c.failure == "" {
		c.failure = cleanFailure(text)
	}
	c.refused = true
}

func (c *cursorConn) recordConversationID(sid string) {
	d, w := c.d, c.w
	c.mu.Lock()
	if c.conversationID == sid {
		c.mu.Unlock()
		return
	}
	c.conversationID = sid
	state := cursorState{ConversationID: sid, Usage: c.usage}
	c.mu.Unlock()

	d.wmu.Lock()
	dir, id, oldNative := w.dir, w.id, w.nativeID
	d.wmu.Unlock()
	if dir != "" {
		_ = saveCursorState(dir, state)
	}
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
	c.mu.Lock()
	if c.running {
		c.mu.Unlock()
		return Result{Detail: "the cursor worker is already running a turn"}
	}
	c.running = true
	c.finishing = true
	c.completed = false
	c.failure = ""
	c.refused = false
	c.result = cursorEvent{}
	c.mu.Unlock()

	bin, err := d.harnessBinary("cursor")
	if err != nil {
		c.mu.Lock()
		c.running, c.finishing = false, false
		c.mu.Unlock()
		return Result{Detail: err.Error()}
	}
	selection := protocol.ParseModelSelection("cursor", "", model, "")
	modelArgs, err := selection.Arguments(nil)
	if err != nil {
		c.mu.Lock()
		c.running, c.finishing = false, false
		c.mu.Unlock()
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
	d.resetIdleNotice(w)
	d.setWorkerStatus(w, "busy")
	// stderr is read too: cursor-agent prints a refused model there.
	errw := &cursorStderr{c: c}
	streams := workerStreams{stdout: c, stderr: errw, lingerDelay: cursorLingerDelay}
	if err := d.spawnWorkerStreams(w, bin, args, env, nil, streams); err != nil {
		c.mu.Lock()
		c.running, c.finishing = false, false
		c.failure = cleanFailure("cursor-agent start: " + err.Error())
		c.mu.Unlock()
		d.setWorkerStatus(w, "idle")
		return Result{Detail: "cursor-agent start: " + err.Error()}
	}
	d.wmu.Lock()
	exited := w.exited
	d.wmu.Unlock()
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		d.finishCursorTurn(w, c, errw, exited, from, m.ID)
	}()
	return Result{Delivered: true}
}

func (d *Daemon) finishCursorTurn(w *worker, c *cursorConn, errw *cursorStderr, exited <-chan struct{}, from, msgID string) {
	if exited != nil {
		<-exited
	}
	c.flush()
	errw.flush()
	d.wmu.Lock()
	stopping := w.stopping || w.doneStatus != ""
	d.wmu.Unlock()
	c.mu.Lock()
	completed, failure, res, refused := c.completed, c.failure, c.result, c.refused
	c.running = false
	c.mu.Unlock()
	if stopping {
		return
	}
	// A refused model is a model failure, not a hand-back. The failure path
	// moves the start to the next model, or ends the worker with the refusal.
	// The tick may have reached the same decision first; the failure path
	// returns at once when it has.
	if refused && d.endFailedWorker(context.Background(), w) {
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
		tail := d.workerLogTail(w)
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
	if _, err := d.handbackToNote(context.Background(), w, req, from, msgID, "", true, nil); err != nil {
		d.Logf("worker %s: cursor hand-back: %v", w.id, err)
		c.mu.Lock()
		c.finishing = false
		c.mu.Unlock()
		if !errors.Is(err, errHandbackDeferred) {
			d.wmu.Lock()
			w.failure = cleanFailure(err.Error())
			d.wmu.Unlock()
			d.endWorker(w, protocol.StopRunFailed)
		}
	}
}
