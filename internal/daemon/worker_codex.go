package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/niparis/agent-net/internal/protocol"
)

// The Codex worker (decision 0008).
//
// Codex has no agent-net adapter and no way to load our tools into a session
// that we do not own, so the daemon drives it. A worker is `codex app-server`,
// Codex's long-lived mode for programs (`codex app-server --help`; the types
// come from `codex app-server generate-ts`, codex-cli 0.163.0):
//
//   - `--listen ws://127.0.0.1:<port>` with `--ws-auth capability-token` and
//     `--ws-token-file <path>`: a WebSocket on the loopback address, guarded by
//     a random token that is in a private file and not on the command line.
//     Unlike stdio, the server stays up when the daemon restarts, so the daemon
//     can connect again (adoption).
//   - The protocol is JSON-RPC. `initialize`, then `thread/start` with the
//     folder and the model, then `turn/start` with the text. The server sends
//     `item/completed` (the final answer is an agentMessage with phase
//     "final_answer"), `thread/tokenUsage/updated` and `turn/completed`.
//   - When a step needs approval, the server sends a request
//     (`item/commandExecution/requestApproval`, `item/fileChange/requestApproval`,
//     `item/permissions/requestApproval`, ...). We decline every one, and the
//     turn fails.
//
// So the daemon registers the thread as a session of harness codex, delivers
// each message from the owner as a turn, and turns the end of each turn into a
// hand-back (the report is the final answer). The model does not need a tool
// for it, and a hand-back cannot be forgotten. The cost is that the worker has
// no agent_message_reply for questions in the middle of the work, and takes messages
// from its owner and from the person only.
//
// The approval policy is "never" and the sandbox is the permission level of the
// project (worker_codex_sandbox.go, decision 0020, which amends 0002 W6). A
// request for approval that still arrives is declined.
type codexLauncher struct{}

func (codexLauncher) start(ctx context.Context, d *Daemon, w *worker) error {
	selection := protocol.ParseModelSelection("codex", "", w.model, "")
	modelArgs, err := selection.Arguments(nil)
	if err != nil {
		return err
	}
	name, effort := splitCodexModel(modelArgs[0])
	if err := d.checkCodexEffort(ctx, name, effort); err != nil {
		return err
	}
	cc, err := d.startCodex(ctx, w)
	if err != nil {
		return err
	}
	params := map[string]any{"cwd": w.path}
	if name != "" {
		params["model"] = name
	}
	cc.sb = d.codexSandboxFor(ctx, w)
	cc.sb.threadParams(params)
	raw, err := cc.call(ctx, "thread/start", params)
	if err != nil {
		cc.close()
		return fmt.Errorf("codex refused the thread: %w", err)
	}
	var started struct {
		Thread struct {
			ID    string `json:"id"`
			Model string `json:"model"`
		} `json:"thread"`
		Model string `json:"model"`
	}
	if json.Unmarshal(raw, &started) != nil || started.Thread.ID == "" {
		cc.close()
		return fmt.Errorf("codex answered without a thread ID: %s", truncate(string(raw), 200))
	}
	cc.thread = started.Thread.ID
	cc.effort = effort
	if effort != "" {
		// The worker shows the model it was started with, and its effort.
		cc.model = codexModelLabel(name, effort)
	} else {
		cc.model = firstNonEmpty(started.Model, started.Thread.Model, name)
	}
	d.wmu.Lock()
	w.codex = cc
	d.wmu.Unlock()
	if err := d.bindWorkerNative(w, cc.thread); err != nil {
		cc.close()
		return err
	}
	return d.registerCodexSession(ctx, w, true)
}

// codexEfforts are the reasoning efforts a Codex worker model may name after a
// colon. Codex lists the levels of each model in `codex debug models`
// (supported_reasoning_levels), and takes one on turn/start as "effort".
var codexEfforts = []string{"low", "medium", "high", "xhigh", "max"}

// splitCodexModel splits "model:effort". A colon followed by anything else is
// part of the model name, as in a dated suffix.
func splitCodexModel(model string) (name, effort string) {
	i := strings.LastIndexByte(model, ':')
	if i <= 0 || i == len(model)-1 {
		return model, ""
	}
	effort = strings.ToLower(model[i+1:])
	for _, e := range codexEfforts {
		if e == effort {
			return model[:i], effort
		}
	}
	return model, ""
}

// codexModelLabel is what the worker shows: the model with its effort.
func codexModelLabel(model, effort string) string {
	if effort == "" {
		return model
	}
	return model + ":" + effort
}

// checkCodexEffort refuses an effort that the model does not list, and names
// the levels it does list. When the catalog cannot be read (an older Codex, or
// a model it does not know), the effort passes through and Codex decides.
func (d *Daemon) checkCodexEffort(ctx context.Context, model, effort string) error {
	if effort == "" {
		return nil
	}
	bin, err := d.harnessBinary("codex")
	if err != nil {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, bin, "debug", "models").Output()
	if err != nil {
		return nil
	}
	levels, known := codexSupportedEfforts(out, model)
	if !known {
		return nil
	}
	for _, l := range levels {
		if l == effort {
			return nil
		}
	}
	supported := strings.Join(levels, ", ")
	if supported == "" {
		supported = "none"
	}
	return fmt.Errorf("codex model %q does not support reasoning effort %q; it supports: %s", model, effort, supported)
}

// codexSupportedEfforts reads the output of `codex debug models`: one entry per
// model with its supported_reasoning_levels. known is false when the model is
// not in the catalog, or the output is not a catalog.
func codexSupportedEfforts(out []byte, model string) (levels []string, known bool) {
	var catalog struct {
		Models []struct {
			Slug   string `json:"slug"`
			Model  string `json:"model"`
			ID     string `json:"id"`
			Levels []struct {
				Effort string `json:"effort"`
			} `json:"supported_reasoning_levels"`
		} `json:"models"`
	}
	if json.Unmarshal(out, &catalog) != nil {
		return nil, false
	}
	for _, m := range catalog.Models {
		if m.Slug != model && m.Model != model && m.ID != model &&
			!strings.EqualFold(m.Slug, model) && !strings.EqualFold(m.Model, model) && !strings.EqualFold(m.ID, model) {
			continue
		}
		if m.Levels == nil {
			return nil, false
		}
		for _, l := range m.Levels {
			if l.Effort != "" {
				levels = append(levels, l.Effort)
			}
		}
		return levels, true
	}
	return nil, false
}

// resume starts a new private app server and reopens the worker's thread with
// thread/resume. Codex keeps the thread on disk, so the conversation and its
// folder continue.
func (codexLauncher) resume(ctx context.Context, d *Daemon, w *worker) error {
	if _, err := w.nativeSessionID("Codex thread"); err != nil {
		return err
	}
	cc, err := d.startCodex(ctx, w)
	if err != nil {
		return err
	}
	cc.sb = d.codexSandboxFor(ctx, w)
	rparams := map[string]any{"threadId": w.nativeID}
	cc.sb.threadParams(rparams)
	raw, err := cc.call(ctx, "thread/resume", rparams)
	if err != nil {
		cc.close()
		return fmt.Errorf("codex does not know the thread any more: %w", err)
	}
	var resumed struct {
		Thread struct {
			ID    string `json:"id"`
			Model string `json:"model"`
		} `json:"thread"`
	}
	name, effort := splitCodexModel(w.model)
	cc.effort = effort
	cc.model = codexModelLabel(name, effort)
	if json.Unmarshal(raw, &resumed) == nil && effort == "" {
		cc.model = firstNonEmpty(resumed.Thread.Model, name)
	}
	cc.thread = w.nativeID
	d.wmu.Lock()
	w.codex = cc
	d.wmu.Unlock()
	return d.registerCodexSession(ctx, w, true)
}

// startCodex starts the private app server and connects to it.
func (d *Daemon) startCodex(ctx context.Context, w *worker) (*codexConn, error) {
	bin, err := d.harnessBinary("codex")
	if err != nil {
		return nil, err
	}
	dir, err := d.workerDir(w)
	if err != nil {
		return nil, err
	}
	token := protocol.NewToken()
	tokenPath := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenPath, []byte(token), 0o600); err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 3; attempt++ {
		port, err := d.workerFreePort()
		if err != nil {
			return nil, err
		}
		addr := "127.0.0.1:" + strconv.Itoa(port)
		args := []string{"app-server", "--listen", "ws://" + addr, "--ws-auth", "capability-token", "--ws-token-file", tokenPath}
		if codexConfigDefinesAgentNet(codexHome(d.cfg)) {
			args = append(args, "-c", "mcp_servers.agent-net.enabled=false")
		}
		if err := d.spawnWorker(w, bin, args, d.workerGitEnv(w, os.Environ(), nil)); err != nil {
			return nil, err
		}
		d.wmu.Lock()
		w.ref = addr
		save := d.prepareWorkerSaveLocked(w)
		d.wmu.Unlock()
		save()
		cc, err := dialCodex(ctx, d, w, addr, token)
		if err == nil || !errors.Is(err, errCodexExited) {
			return cc, err
		}
		d.killGroup(w)
	}
	return nil, errCodexExited
}

// adopt connects again to the app server of a worker that survived a restart
// of the daemon, and takes its thread back.
func (codexLauncher) adopt(ctx context.Context, d *Daemon, w *worker) error {
	tok, err := os.ReadFile(filepath.Join(d.setWorkerDir(w), "token"))
	if err != nil || w.ref == "" || w.nativeID == "" {
		return errors.New("the connection details of the Codex worker are gone")
	}
	cc, err := dialCodex(ctx, d, w, w.ref, strings.TrimSpace(string(tok)))
	if err != nil {
		return err
	}
	cc.thread = w.nativeID
	// The in-flight turn belongs to the last recorded request. Restore it
	// before subscribing: completion can arrive as soon as resume starts.
	if w.taskMsg == "" || w.owner == "" {
		cc.close()
		return errors.New("the request for the Codex turn is gone")
	}
	cc.running = true
	cc.cur = &codexJob{from: w.owner, msgID: w.taskMsg}
	name, effort := splitCodexModel(w.model)
	cc.effort, cc.model = effort, codexModelLabel(name, effort)
	cc.sb = d.codexSandboxFor(ctx, w)
	rparams := map[string]any{"threadId": w.nativeID}
	cc.sb.threadParams(rparams)
	raw, err := cc.call(ctx, "thread/resume", rparams)
	if err != nil {
		cc.close()
		return fmt.Errorf("codex does not know the thread any more: %w", err)
	}
	var resumed struct {
		Thread struct {
			Status struct {
				Type string `json:"type"`
			} `json:"status"`
			Turns []struct {
				Status string `json:"status"`
				Error  *struct {
					Message string `json:"message"`
				} `json:"error"`
				Items []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"items"`
			} `json:"turns"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(raw, &resumed); err != nil {
		cc.close()
		return fmt.Errorf("cannot read the resumed Codex thread: %w", err)
	}
	thread := resumed.Thread
	if thread.Status.Type != "active" && thread.Status.Type != "idle" {
		cc.close()
		return fmt.Errorf("cannot restore the Codex turn: thread status %q", thread.Status.Type)
	}
	if thread.Status.Type == "idle" {
		if len(thread.Turns) == 0 {
			cc.close()
			return errors.New("cannot restore the Codex turn: no turns in the resumed thread")
		}
		status := thread.Turns[len(thread.Turns)-1].Status
		if status != "completed" && status != "failed" && status != "interrupted" {
			cc.close()
			return fmt.Errorf("cannot restore the Codex turn: turn status %q", status)
		}
	}
	d.wmu.Lock()
	w.codex = cc
	d.wmu.Unlock()
	if err := d.registerCodexSession(ctx, w, false); err != nil {
		cc.close()
		return err
	}
	d.wmu.Lock()
	hasIdleNotice := !w.idleNoticeSince.IsZero()
	d.wmu.Unlock()
	if thread.Status.Type == "active" {
		if hasIdleNotice {
			d.resetIdleNotice(w)
		}
		d.setWorkerStatus(w, "busy")
		return nil
	}
	if hasIdleNotice {
		// The turn already ended and its automatic hand-back failed. Keep the
		// saved idle period instead of handing back again on adoption.
		cc.mu.Lock()
		cc.running, cc.cur = false, nil
		cc.mu.Unlock()
		d.setWorkerStatus(w, "idle")
		return nil
	}
	turn := thread.Turns[len(thread.Turns)-1]
	var final, errMsg string
	for _, item := range turn.Items {
		if item.Type == "agentMessage" && item.Text != "" {
			final = item.Text
		}
	}
	if turn.Error != nil {
		errMsg = turn.Error.Message
	}
	cc.mu.Lock()
	// A live completion can race the resume response. Do not overwrite it or
	// hand back a second time if the notification already finished the turn.
	if cc.cur != nil {
		cc.final = final
	}
	cc.mu.Unlock()
	cc.finishTurn(turn.Status, errMsg)
	return nil
}

// end closes the connection and takes the session out of the registry.
func (codexLauncher) end(d *Daemon, w *worker) {
	d.wmu.Lock()
	cc, native := w.codex, w.nativeID
	d.wmu.Unlock()
	if cc != nil {
		cc.close()
	}
	if native == "" {
		return
	}
	d.mu.Lock()
	ls := d.sessions[key("codex", native)]
	delete(d.sessions, key("codex", native))
	d.mu.Unlock()
	if ls != nil && ls.sessionID != "" {
		d.call(context.Background(), "session.remove", protocol.SessionRemove{SessionID: ls.sessionID})
	}
}

func (codexLauncher) stats(ctx context.Context, _ *Daemon, w *worker) workerStats {
	if w.codex == nil {
		return workerStats{}
	}
	return w.codex.stats()
}

// registerCodexSession makes the thread a session of the daemon, with the
// worker flag. At a start it waits until the gateway has given it an ID. After
// a restart it does not wait: the link may not be up yet, and the daemon sends
// all its sessions when it connects.
func (d *Daemon) registerCodexSession(ctx context.Context, w *worker, wait bool) error {
	d.wmu.Lock()
	native, model, path, pid := w.nativeID, w.model, w.path, w.pid
	if cc := w.codex; cc != nil && cc.model != "" {
		model = cc.model
	}
	d.wmu.Unlock()
	info := protocol.SessionInfo{Harness: "codex", NativeID: native, PID: pid, Cwd: path,
		Status: "idle", Delivery: "codex-app-server", Repo: d.repo.Refresh(path),
		Mode: protocol.ModeBackground, Model: protocol.CleanModel(model), Worker: d.workerInfo(w)}
	return d.registerWorkerSession(ctx, w, info, wait)
}

// ---- delivery ----

// deliverWorker delivers a message to a Codex worker, which is driven turn by
// turn in its private app server. The adapter (codex_peers.go) calls it for the
// sessions that are workers.
func (c *codexAdapter) deliverWorker(w *worker, m protocol.Message) Result {
	c.d.wmu.Lock()
	cc, owner := w.codex, w.owner
	c.d.wmu.Unlock()
	if cc == nil {
		return Result{Detail: "the Codex worker is not connected"}
	}
	person := m.FromHarness == protocol.OwnerHarness
	// An automatic task comes from the reserved agent-net sender. The worker
	// still answers the session that started it, not agent-net itself.
	automatic := m.From == "agent-net" && protocol.IsWorkerTask(m)
	if m.From != owner && !person && !automatic {
		return Result{Detail: "a Codex worker takes messages from the session that started it, and from the person at the machine, not from other agents"}
	}
	from := m.From
	if automatic {
		from = owner
	}
	text := codexWorkerText(m)
	j := codexJob{from: from, msgID: m.ID, text: text}
	for {
		cc.mu.Lock()
		ending := cc.ending
		cc.mu.Unlock()
		if ending == nil {
			if cc.submit(j) {
				return Result{Delivered: true}
			}
			continue
		}
		<-ending
		if _, err := c.d.resumeWorkerSession(context.Background(), m.To, owner, false); err != nil {
			return Result{Detail: err.Error()}
		}
		w = c.d.workerBySession(m.To)
		if w == nil {
			return Result{Detail: "the Codex worker could not be resumed"}
		}
		c.d.wmu.Lock()
		cc = w.codex
		c.d.wmu.Unlock()
		if cc == nil {
			return Result{Detail: "the Codex worker is not connected"}
		}
	}
}

func codexWorkerText(m protocol.Message) string {
	text := m.Body
	const brief = "[agent-net worker brief]"
	if protocol.IsWorkerTask(m) && strings.HasPrefix(text, brief) {
		text = brief + protocol.NeutralizeMarkers(strings.TrimPrefix(text, brief))
	} else {
		text = protocol.NeutralizeMarkers(text)
	}
	if m.FromHarness == protocol.OwnerHarness && !protocol.IsWorkerTask(m) {
		text = "Message from your user, in person:\n" + text
	}
	if m.AuthorityNote != "" {
		text += "\n[agent-net] " + m.AuthorityNote
	}
	if m.ApprovalNote != "" {
		text += "\n[agent-net] " + m.ApprovalNote
	}
	for _, note := range m.CitedNotes {
		text += "\n[agent-net] " + note
	}
	return text
}

// ---- the connection ----

type codexJob struct{ from, msgID, text string }

type codexConn struct {
	d *Daemon
	w *worker
	c *websocket.Conn

	wmu sync.Mutex // writes

	mu            sync.Mutex
	next          int
	pending       map[int]chan codexAnswer
	thread        string
	model         string
	effort        string // reasoning effort on every turn, from "model:effort"
	running       bool
	cur           *codexJob
	queue         []codexJob
	sb            codexSandbox // the permissions of the worker (decision 0020)
	final         string
	texts         []string
	sandboxDenied bool
	tokens        struct{ in, out, reasoning, cacheRead, cacheWrite float64 }
	// contextTokens and contextLimit come from the last turn's usage and the
	// model context window in thread/tokenUsage/updated.
	contextTokens, contextLimit int64
	closed                      bool
	ending                      chan struct{}
}

type codexAnswer struct {
	result json.RawMessage
	err    error
}

type codexMsg struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// dialCodex connects to the app server (it may still be starting) and says
// initialize.
var errCodexExited = errors.New("codex app-server exited at start")

func dialCodex(ctx context.Context, d *Daemon, w *worker, addr, token string) (*codexConn, error) {
	var c *websocket.Conn
	for {
		var err error
		dctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		c, _, err = websocket.Dial(dctx, "ws://"+addr, &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}}})
		cancel()
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("codex app-server did not accept a connection in time: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		if d.gone(w) {
			return nil, errCodexExited
		}
	}
	c.SetReadLimit(32 << 20)
	cc := &codexConn{d: d, w: w, c: c, pending: map[int]chan codexAnswer{}}
	go cc.readLoop()
	if _, err := cc.call(ctx, "initialize", map[string]any{"clientInfo": map[string]any{"name": "agent-net", "title": nil, "version": d.helloVersion()}}); err != nil {
		cc.close()
		return nil, fmt.Errorf("codex initialize: %w", err)
	}
	if err := cc.write(map[string]any{"method": "initialized"}); err != nil {
		cc.close()
		return nil, err
	}
	return cc, nil
}

func (cc *codexConn) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	cc.wmu.Lock()
	defer cc.wmu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return cc.c.Write(ctx, websocket.MessageText, b)
}

func (cc *codexConn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	ch := make(chan codexAnswer, 1)
	cc.mu.Lock()
	cc.next++
	id := cc.next
	cc.pending[id] = ch
	cc.mu.Unlock()
	if err := cc.write(map[string]any{"id": id, "method": method, "params": params}); err != nil {
		cc.mu.Lock()
		delete(cc.pending, id)
		cc.mu.Unlock()
		return nil, err
	}
	select {
	case a := <-ch:
		return a.result, a.err
	case <-ctx.Done():
		cc.mu.Lock()
		delete(cc.pending, id)
		cc.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (cc *codexConn) close() {
	cc.mu.Lock()
	cc.closed = true
	cc.mu.Unlock()
	cc.c.Close(websocket.StatusNormalClosure, "")
}

func (cc *codexConn) readLoop() {
	for {
		_, data, err := cc.c.Read(context.Background())
		if err != nil {
			cc.mu.Lock()
			closed := cc.closed
			for id, ch := range cc.pending {
				ch <- codexAnswer{err: errors.New("the connection to codex app-server ended")}
				delete(cc.pending, id)
			}
			cc.mu.Unlock()
			if !closed {
				cc.d.Logf("worker %s: the connection to codex app-server ended: %v", cc.w.id, err)
			}
			return
		}
		var m codexMsg
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		switch {
		case m.Method != "" && len(m.ID) > 0:
			cc.serverRequest(m)
		case m.Method != "":
			cc.notification(m)
		case len(m.ID) > 0:
			var id int
			if json.Unmarshal(m.ID, &id) != nil {
				continue
			}
			cc.mu.Lock()
			ch := cc.pending[id]
			delete(cc.pending, id)
			cc.mu.Unlock()
			if ch == nil {
				continue
			}
			if m.Error != nil {
				ch <- codexAnswer{err: errors.New(m.Error.Message)}
			} else {
				ch <- codexAnswer{result: m.Result}
			}
		}
	}
}

// serverRequest answers every request from the server with no. agent-net never
// approves for a worker: the approval policy is "never", and the turn fails
// rather than waiting for an answer nobody can give.
func (cc *codexConn) serverRequest(m codexMsg) {
	var result any
	switch m.Method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		result = map[string]any{"decision": "decline"}
	case "execCommandApproval", "applyPatchApproval":
		result = map[string]any{"decision": "denied"}
	case "mcpServer/elicitation/request":
		result = map[string]any{"action": "decline", "content": nil, "_meta": nil}
	}
	var resp map[string]any
	if result != nil {
		resp = map[string]any{"id": m.ID, "result": result}
	} else {
		resp = map[string]any{"id": m.ID, "error": map[string]any{"code": -32601, "message": "agent-net does not answer " + m.Method}}
	}
	if err := cc.write(resp); err != nil {
		cc.d.Logf("worker %s: answer to %s: %v", cc.w.id, m.Method, err)
	}
}

func (cc *codexConn) notification(m codexMsg) {
	var p struct {
		ThreadID string `json:"threadId"`
		Item     struct {
			Type             string `json:"type"`
			Text             string `json:"text"`
			Phase            string `json:"phase"`
			Status           string `json:"status"`
			AggregatedOutput string `json:"aggregatedOutput"`
		} `json:"item"`
		Turn struct {
			Status string `json:"status"`
			Error  *struct {
				Message        string          `json:"message"`
				CodexErrorInfo json.RawMessage `json:"codexErrorInfo"`
			} `json:"error"`
		} `json:"turn"`
	}
	if json.Unmarshal(m.Params, &p) != nil {
		return
	}
	cc.mu.Lock()
	mine := p.ThreadID == "" || p.ThreadID == cc.thread
	cc.mu.Unlock()
	if !mine {
		return
	}
	switch m.Method {
	case "item/completed":
		if p.Item.Type == "commandExecution" && p.Item.Status == "failed" && sandboxDenial(p.Item.AggregatedOutput) {
			cc.mu.Lock()
			cc.sandboxDenied = true
			cc.mu.Unlock()
		}
		if p.Item.Type != "agentMessage" || p.Item.Text == "" {
			return
		}
		cc.mu.Lock()
		cc.texts = append(cc.texts, p.Item.Text)
		if p.Item.Phase == "final_answer" || p.Item.Phase == "" {
			cc.final = p.Item.Text
		}
		cc.mu.Unlock()
	case "thread/tokenUsage/updated":
		var u struct {
			TokenUsage struct {
				Last               codexTokenUsage `json:"last"`
				Total              codexTokenUsage `json:"total"`
				ModelContextWindow *float64        `json:"modelContextWindow"`
			} `json:"tokenUsage"`
		}
		if json.Unmarshal(m.Params, &u) != nil {
			return
		}
		last, t := u.TokenUsage.Last, u.TokenUsage.Total
		cc.mu.Lock()
		// Codex counts the cached tokens inside the input tokens. The tokens
		// the model saw on the last step are its input, cached or not, plus the
		// cache write.
		cc.contextTokens = int64(last.Input + last.CacheWrite)
		if u.TokenUsage.ModelContextWindow != nil {
			cc.contextLimit = int64(*u.TokenUsage.ModelContextWindow)
		}
		cc.tokens.in, cc.tokens.out, cc.tokens.reasoning = t.Input-t.Cached, t.Output, t.Reasoning
		cc.tokens.cacheRead, cc.tokens.cacheWrite = t.Cached, t.CacheWrite
		cc.mu.Unlock()
	case "turn/completed":
		errMsg := ""
		if p.Turn.Error != nil {
			errMsg = p.Turn.Error.Message
			if string(p.Turn.Error.CodexErrorInfo) == `"sandboxError"` {
				cc.mu.Lock()
				cc.sandboxDenied = true
				cc.mu.Unlock()
			}
		}
		cc.finishTurn(p.Turn.Status, errMsg)
	}
}

func (cc *codexConn) stats() workerStats {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	t := cc.tokens
	return workerStats{Tokens: tokenText(t.in, t.out, t.reasoning, t.cacheRead, t.cacheWrite), Model: cc.model,
		ContextTokens: cc.contextTokens, ContextLimit: cc.contextLimit,
		TotalTokens: int64(t.in + t.out + t.reasoning),
		Usage:       protocol.RunTokens{In: t.in, Out: t.out, Reasoning: t.reasoning, CacheRead: t.cacheRead, CacheWrite: t.cacheWrite}}
}

// submit runs a message as a turn, or queues it behind the running one.
func (cc *codexConn) submit(j codexJob) bool {
	cc.mu.Lock()
	if cc.ending != nil {
		cc.mu.Unlock()
		return false
	}
	if cc.running {
		cc.queue = append(cc.queue, j)
		cc.mu.Unlock()
		return true
	}
	cc.running = true
	cc.mu.Unlock()
	go cc.startTurn(j)
	return true
}

func (cc *codexConn) startTurn(j codexJob) {
	cc.d.resetIdleNotice(cc.w)
	cc.mu.Lock()
	cc.cur = &j
	cc.final, cc.texts = "", nil
	cc.sandboxDenied = false
	thread, sb := cc.thread, cc.sb
	effort := cc.effort
	cc.mu.Unlock()
	cc.d.setWorkerStatus(cc.w, "busy")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tparams := map[string]any{"threadId": thread, "approvalPolicy": "never",
		"input": []map[string]any{{"type": "text", "text": j.text}}}
	if effort != "" {
		tparams["effort"] = effort
	}
	if sb.policy != nil {
		tparams["sandboxPolicy"] = sb.policy
	}
	_, err := cc.call(ctx, "turn/start", tparams)
	if err != nil {
		cc.finishTurn("failed", "codex refused the turn: "+err.Error())
	}
}

// finishTurn turns the end of a turn into a hand-back, then starts the next
// queued message.
func (cc *codexConn) finishTurn(turnStatus, errMsg string) {
	cc.mu.Lock()
	j := cc.cur
	if !cc.running || j == nil {
		cc.mu.Unlock()
		return
	}
	cc.cur = nil
	final, texts, denied := cc.final, cc.texts, cc.sandboxDenied || sandboxDenial(errMsg)
	cc.final, cc.texts = "", nil
	cc.mu.Unlock()
	if final == "" && len(texts) > 0 {
		final = texts[len(texts)-1]
	}
	status, report := protocol.StatusDone, final
	switch {
	case turnStatus == "failed":
		status = protocol.StatusFailed
		report = "The Codex turn failed: " + firstNonEmpty(errMsg, "no reason given") + ifText("\n\nLast message:\n", final)
	case turnStatus == "interrupted":
		status = protocol.StatusFailed
		report = "The Codex turn was interrupted." + ifText("\n\nLast message:\n", final)
	case strings.TrimSpace(report) == "":
		report = "(Codex ended the turn with no message.)"
	}
	var complete *bool
	if status == protocol.StatusDone {
		if v, ok := codexReportComplete(report); ok {
			complete = &v
		}
	}
	go func() {
		note := ""
		if denied && status == protocol.StatusFailed {
			note = "blocked by the sandbox (" + protocol.WorkerPermissionsOrDefault(cc.w.permissions) + ")"
		}
		req := protocol.WorkerHandbackRequest{Report: report, Status: status, Complete: complete}
		_, err := cc.d.handbackToNote(context.Background(), cc.w, req, j.from, j.msgID, note, false)
		if errors.Is(err, errHandbackDeferred) {
			// The daemon stopped while the hand-back waited for the gateway
			// link. Nothing marks the turn handled, so the next daemon hands
			// it back again when it adopts the worker.
			cc.d.Logf("worker %s: hand-back left for the next daemon: %v", cc.w.id, err)
			return
		}
		if err != nil {
			cc.d.Logf("worker %s: hand-back: %v", cc.w.id, err)
			// The next turn is not admitted (cc.running) until the refusal
			// and its idle period are saved, which adoption reads as "this
			// turn is handled", and the caller is told.
			cc.d.codexRefused(cc.w, req, final, err)
		}
		cc.mu.Lock()
		var next *codexJob
		var idleSession *localSession
		if len(cc.queue) > 0 {
			n := cc.queue[0]
			cc.queue = cc.queue[1:]
			next = &n
		} else if err != nil {
			idleSession = cc.d.changeWorkerStatus(cc.w, "idle")
			cc.running = false
		} else {
			cc.ending = make(chan struct{})
		}
		cc.mu.Unlock()
		if next == nil && err != nil {
			if idleSession != nil {
				cc.d.persistActivity(idleSession)
				go cc.d.pushSession(idleSession)
			}
			return
		}
		if next != nil {
			cc.d.wmu.Lock()
			cc.w.doneStatus = ""
			cc.w.donePartial = false
			cc.w.handbackReport = ""
			save := cc.d.prepareWorkerSaveLocked(cc.w)
			cc.d.wmu.Unlock()
			save()
			cc.startTurn(*next)
			return
		}
		cc.d.endWorker(cc.w, protocol.StopHandback)
		close(cc.ending)
	}()
}

// sandboxDenial requires explicit sandbox wording, not a generic permission error.
func sandboxDenial(s string) bool {
	s = strings.ToLower(s)
	return strings.Contains(s, "sandbox") && (strings.Contains(s, "denied") || strings.Contains(s, "not permitted") || strings.Contains(s, "violation"))
}

// codexReportComplete reads the line the Codex brief asks for, at the start
// or the end of a report: "complete: yes" or "complete: no". The last line
// wins when both carry one. ok is false when the report has none (the work
// then counts as complete).
func codexReportComplete(report string) (complete, ok bool) {
	return protocol.WorkerReportComplete(report)
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

func ifText(prefix, s string) string {
	if s == "" {
		return ""
	}
	return prefix + s
}

// codexTokenUsage is the token count Codex reports for the last step, or in total.
type codexTokenUsage struct {
	Input      float64 `json:"inputTokens"`
	Cached     float64 `json:"cachedInputTokens"`
	CacheWrite float64 `json:"cacheWriteInputTokens"`
	Output     float64 `json:"outputTokens"`
	Reasoning  float64 `json:"reasoningOutputTokens"`
}

// refuseCleanup keeps the row of a Codex worker whose thread ID is not a UUID.
// Codex's delete --force only accepts a UUID.
func (codexLauncher) refuseCleanup(r workerRow) error {
	if r.NativeID != "" {
		if _, err := uuid.Parse(r.NativeID); err != nil {
			return workerSessionSafetyError("invalid worker thread ID: " + err.Error())
		}
	}
	return nil
}

// Codex keeps the conversation under CODEX_HOME, not in the worker folder, so
// the folder can go even when session deletion is off.
func (codexLauncher) preserveFolder() bool { return false }

// deleteSession has Codex remove its own rollout and database entries for the
// worker's thread. --force only accepts a UUID, so a thread name can never
// select an owner session.
func (codexLauncher) deleteSession(ctx context.Context, d *Daemon, r workerRow) error {
	home := codexHome(d.cfg)
	before := codexWorkerBytes(home, r.NativeID)
	bin, err := d.harnessBinary("codex")
	if err != nil {
		return &codexWorkerDeleteError{cause: err}
	}
	cmd := exec.CommandContext(ctx, bin, "delete", "--force", r.NativeID)
	cmd.Env = workerEnv(os.Environ(), map[string]string{"CODEX_HOME": home})
	var output bytes.Buffer
	captured := &limitedBuffer{b: &output}
	cmd.Stdout, cmd.Stderr = captured, captured
	if err := cmd.Run(); err != nil {
		text := strings.ToLower(output.String())
		if codexWorkerThreadNotFound(text, r.NativeID) {
			return nil
		}
		return &codexWorkerDeleteError{cause: err}
	}
	if d.log != nil {
		d.Logf("worker.session.deleted worker=%s harness=codex session=%s bytes_freed=%d", r.ID, r.NativeID, before-codexWorkerBytes(home, r.NativeID))
	}
	return nil
}

// Count matching rollout files only; shared database pages may remain allocated.
func codexWorkerBytes(home, id string) int64 {
	var size int64
	for _, sub := range []string{"sessions", "archived_sessions"} {
		size += matchingFileBytes(filepath.Join(home, sub), func(name string) bool {
			return strings.HasSuffix(name, "-"+id+".jsonl")
		})
	}
	return size
}

// Do not expose harness stderr, which may contain paths or credentials, in logs.
// Keep the classification separate from safety errors such as a live worker.
type codexWorkerDeleteError struct {
	cause error
}

func (e *codexWorkerDeleteError) Error() string { return fmt.Sprintf("codex delete: %v", e.cause) }
func (e *codexWorkerDeleteError) Unwrap() error { return e.cause }

func codexWorkerThreadNotFound(text, id string) bool {
	for _, subject := range []string{"thread", "session"} {
		if strings.Contains(text, subject+" not found") || strings.Contains(text, subject+" "+id+" not found") || strings.Contains(text, "no "+subject+" found") {
			return true
		}
	}
	return false
}
