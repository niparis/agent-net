package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The CTO on Codex is one thread of the owner's shared app server, in
// <state>/cto/codex, started and resumed as any owner thread is:
//
//   - Its thread config holds the cto role server (`agent-net cto-mcp --codex`),
//     turns the owner's own agent-net server off, and sets approval "never" and
//     full access (decision 0157). The server's skills/extraRoots call has no
//     thread argument, so the CTO's skill is a project skill of its folder.
//   - Every thread's MCP child has the same parent, so the daemon admits only
//     the active thread (activeCTOCodexThread).
//   - The codexAdapter delivers to it and reads it. Discovery does not list it
//     as a session: the CTO has its own.
//   - The daemon keeps a subscription while it holds the thread, and releases
//     it when the CTO leaves it. A daemon stop leaves the thread running.

// ctoCodexMCP is the CTO's MCP server name in Codex. Codex names a tool
// mcp__<server>__<tool>, as Claude Code does.
const ctoCodexMCP = "agent-net-cto"

type codexCTOHarness struct{}

func (codexCTOHarness) name() string { return "codex" }
func (codexCTOHarness) send(ctx context.Context, d *Daemon, text string) (any, error) {
	return d.codexCTOSend(ctx, text)
}
func (codexCTOHarness) sendSystem(ctx context.Context, d *Daemon, label, text string) (any, error) {
	return d.codexCTOSend(ctx, ctoSystemPromptText(label, text))
}
func (codexCTOHarness) newConversation(ctx context.Context, d *Daemon) (any, error) {
	return d.codexCTONew(ctx)
}
func (codexCTOHarness) events(ctx context.Context, d *Daemon, index int) (protocol.CTOEvents, error) {
	return d.codexCTOEvents(ctx, index)
}

func (d *Daemon) codexCTODir() string {
	return filepath.Join(d.cfg.StateDir, protocol.RoleCTO, "codex")
}

func (d *Daemon) codexAdapter() *codexAdapter {
	a, _ := d.adapters["codex"].(*codexAdapter)
	return a
}

// activeCTOCodexThread is the thread the CTO runs in now, or "" when the CTO
// is not on Codex, has no conversation or was stopped by the owner. It is read
// from the state, so it holds across a daemon restart.
func (d *Daemon) activeCTOCodexThread() string {
	var harness string
	var stopped bool
	err := d.st.db.QueryRow(`SELECT active_harness, stopped_by_owner FROM cto WHERE id=1`).Scan(&harness, &stopped)
	if err != nil || harness != "codex" || stopped {
		return ""
	}
	thread, err := d.ctoConversation("codex")
	if err != nil {
		return ""
	}
	return thread
}

// codexCTOLive says whether the shared app server has the CTO's thread open.
func (d *Daemon) codexCTOLive() bool {
	a, thread := d.codexAdapter(), d.activeCTOCodexThread()
	return a != nil && thread != "" && a.isThread(thread)
}

// codexCTOThread returns the CTO's thread, loaded on the shared app server:
// the stored one, resumed, or a new one (fresh). The caller holds
// ctoDispatchMu.
func (d *Daemon) codexCTOThread(ctx context.Context) (thread string, fresh bool, err error) {
	a := d.codexAdapter()
	if a == nil || d.cfg.CodexHome == "" {
		return "", false, errors.New("this daemon has no Codex support")
	}
	stored, err := d.ctoConversation("codex")
	if err != nil {
		return "", false, err
	}
	d.cto.mu.Lock()
	held := d.codexCTOThreadID
	d.cto.mu.Unlock()
	if stored != "" && held == stored && d.holdsOwnerCodex(stored) && a.isThread(stored) {
		return stored, false, nil
	}
	model := d.codexCTOModel(ctx)
	ctx, cancel := context.WithTimeout(ctx, d.workerSettings("").StartTimeout)
	defer cancel()
	rpc, err := d.dialOwnerCodex(ctx)
	if err != nil {
		return "", false, err
	}
	retained := false
	defer func() {
		if !retained {
			rpc.close()
		}
	}()
	dir := d.codexCTODir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", false, err
	}
	d.prepareCTOSkillForStart("codex")
	spec := d.ctoRoleSpec(ctx)
	params := map[string]any{"cwd": dir}
	if block := roleInstructionsBlock(spec.InitialPrompt, spec.Skills); block != "" {
		params["developerInstructions"] = block
	}
	config := d.codexOwnerRolePolicy(ctx, protocol.StartedSession{MCPProfile: string(spec.MCPProfile), FullPower: spec.FullPower}, params)
	setCodexModel(params, config, model)
	params["config"] = config
	var raw json.RawMessage
	if stored != "" {
		params["threadId"] = stored
		if raw, err = rpc.call(ctx, "thread/resume", params); err != nil {
			d.Logf("cto.codex resume of %s failed, a new thread starts: %v", stored, err)
			delete(params, "threadId")
			stored = ""
		}
	}
	thread = stored
	if thread == "" {
		if raw, err = rpc.call(ctx, "thread/start", params); err != nil {
			return "", false, fmt.Errorf("codex refused the CTO thread: %w", err)
		}
		var started struct {
			Thread struct {
				ID string `json:"id"`
			} `json:"thread"`
		}
		if json.Unmarshal(raw, &started) != nil || started.Thread.ID == "" {
			return "", false, fmt.Errorf("codex answered without a thread ID: %s", truncate(string(raw), 200))
		}
		thread, fresh = started.Thread.ID, true
		if err := d.recordCodexCTOThread(thread); err != nil {
			return "", false, err
		}
	}
	d.recordCodexCTOModelFromAnswer(ctx, raw)
	d.liftOpenCodeStop("codex", thread)
	d.retainOwnerCodex(thread, rpc)
	retained = true
	d.cto.mu.Lock()
	old := d.codexCTOThreadID
	d.codexCTOThreadID = thread
	d.cto.mu.Unlock()
	if old != "" && old != thread {
		d.releaseCTOThread(old)
	}
	d.Logf("cto.start harness=codex")
	// The adapter delivers to and reports only the threads it has listed.
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for !a.isThread(thread) {
		select {
		case a.kick <- struct{}{}:
		default:
		}
		select {
		case <-ctx.Done():
			return "", false, fmt.Errorf("the Codex app server did not list the CTO thread: %w", ctx.Err())
		case <-ticker.C:
		}
	}
	return thread, fresh, nil
}

// releaseCTOThread ends the daemon's subscription to a thread the CTO left, so
// Codex may unload it.
func (d *Daemon) releaseCTOThread(thread string) {
	d.ownerCodexMu.Lock()
	sub := d.ownerCodex[thread]
	d.ownerCodexMu.Unlock()
	if rpc, ok := sub.(ownerCodexRPC); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := rpc.call(ctx, "thread/unsubscribe", map[string]any{"threadId": thread}); err != nil {
			d.Logf("cto.codex unsubscribe of %s: %v", thread, err)
		}
	}
	d.releaseOwnerCodex(thread)
}

// detachCodexCTOLocked forgets the CTO's thread under cto.mu and returns its
// release, which runs after cto.mu is released (B12). The thread stays on
// disk, so the next start resumes it.
func (d *Daemon) detachCodexCTOLocked(reason string) ctoStop {
	thread := d.codexCTOThreadID
	if thread == "" {
		return nil
	}
	d.codexCTOThreadID = ""
	return ctoStop{func() {
		d.releaseCTOThread(thread)
		d.Logf("cto.stop harness=codex reason=%s", reason)
		d.scheduleCTOPresence()
	}}
}

// codexCTOSend queues one message in the CTO's thread and starts its delivery
// confirm.
func (d *Daemon) codexCTOSend(ctx context.Context, text string) (any, error) {
	thread, fresh, err := d.codexCTOThread(ctx)
	if err != nil {
		return nil, err
	}
	// A new thread has the start block in its developer instructions. After a
	// compaction the next turn carries it again.
	if d.takeStartContextDue(d.ctoSessionID()) && !fresh {
		text = prependStartBlock(d.ctoStartBlock(ctx), text)
	}
	msgID, _ := ctx.Value(ctoMessageIDKey{}).(string)
	if msgID == "" {
		msgID = protocol.NewToken()
	}
	a := d.codexAdapter()
	rpc := a.client()
	if rpc == nil {
		return nil, errors.New("agent-net is not connected to the Codex app server")
	}
	a.expectQueuedNotice(msgID)
	if err := a.queueAdd(ctx, rpc, thread, msgID, text); err != nil {
		a.forgetQueuedNotice(msgID)
		return nil, fmt.Errorf("codex refused the message: %w", err)
	}
	a.watchQueuedDelivery("cto", protocol.SessionInfo{Harness: "codex", NativeID: thread}, protocol.Message{ID: msgID}, text, func() bool {
		d.cto.mu.Lock()
		defer d.cto.mu.Unlock()
		return d.codexCTOThreadID == thread
	})
	return map[string]string{"session_id": thread}, nil
}

// codexCTONew ends the Codex conversation. The next message starts a new
// thread.
func (d *Daemon) codexCTONew(ctx context.Context) (any, error) {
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
	if err := d.endCTOConversation("codex", latest.ID); err != nil {
		return nil, err
	}
	d.cto.mu.Lock()
	stop := d.detachCodexCTOLocked("new_conversation")
	d.cto.mu.Unlock()
	stop.run()
	return struct{}{}, nil
}

// noteCodexCTOCompaction marks the start block due when Codex compacted the
// CTO's thread.
func (d *Daemon) noteCodexCTOCompaction(method string, raw json.RawMessage) {
	var p struct {
		ThreadID string `json:"threadId"`
		Item     struct {
			Type string `json:"type"`
		} `json:"item"`
	}
	item := method == "item/completed"
	if (!item && method != "thread/compacted") || json.Unmarshal(raw, &p) != nil ||
		(item && p.Item.Type != "contextCompaction") || p.ThreadID == "" || p.ThreadID != d.activeCTOCodexThread() {
		return
	}
	if item {
		d.noteCompacted("codex", p.ThreadID, d.ctoNowTime().Unix(), "codex")
	}
	d.markStartContextDue(d.ctoSessionID())
}

// codexCTOModel is the model of the CTO's Codex thread; empty is Codex's own
// default.
func (d *Daemon) codexCTOModel(ctx context.Context) string {
	settings, err := d.ctoSettings(ctx, protocol.CTOSettingsRequest{})
	if err != nil {
		return ""
	}
	return settings.CodexModel
}

// recordCodexCTOThread stores a new CTO thread as the Codex conversation, and
// gives it the actions recorded before it had one.
func (d *Daemon) recordCodexCTOThread(id string) error {
	tx, err := d.st.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = setCTOConversationExec(tx, "codex", id); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE cto_actions SET session_id=? WHERE session_id='' AND harness='codex'`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// codexThreadModel reads the model in a thread/start or thread/resume answer.
// The protocol names it at the top of the answer; the thread object carries it
// too, so the thread's own model is the fallback.
func codexThreadModel(raw json.RawMessage) string {
	var answer struct {
		Model  string `json:"model"`
		Thread struct {
			Model string `json:"model"`
		} `json:"thread"`
	}
	if json.Unmarshal(raw, &answer) != nil {
		return ""
	}
	if answer.Model != "" {
		return answer.Model
	}
	return answer.Thread.Model
}

// recordCodexCTOModelFromAnswer stores the model the app server reports when
// the saved Codex model is empty, so the CTO's record and the owner's screen
// name what the thread really runs on.
func (d *Daemon) recordCodexCTOModelFromAnswer(ctx context.Context, raw json.RawMessage) {
	if model := codexThreadModel(raw); model != "" {
		if err := d.recordCodexCTOModel(ctx, model); err != nil {
			d.Logf("cto.codex model record: %v", err)
		}
	}
}

// recordCodexCTOModel fills an empty Codex model with the one the app server
// reports. A model the owner chose is never replaced. The setting is updated
// too when the list's first entry gained the model, so the owner reads the
// same entry the CTO runs.
func (d *Daemon) recordCodexCTOModel(ctx context.Context, model string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return nil
	}
	perHarness, harness, err := d.localCTOModelSettings()
	if err != nil {
		return err
	}
	if perHarness.Codex != "" {
		return nil
	}
	tx, err := d.st.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`UPDATE cto SET codex_model=? WHERE id=1`, model); err != nil {
		return err
	}
	var raw string
	if err = tx.QueryRow(`SELECT models FROM cto WHERE id=1`).Scan(&raw); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var models []protocol.RoleModel
	if raw != "" {
		models, err = protocol.ParseRoleModels(raw)
		if err != nil {
			return err
		}
		for i := range models {
			if models[i].Harness == "codex" && models[i].Model == "" {
				models[i].Model = model
				models[i].Provider = protocol.ProfileProvider("codex", model)
				if _, err = tx.Exec(`UPDATE cto SET models=? WHERE id=1`, protocol.FormatRoleModels(models)); err != nil {
					return err
				}
				break
			}
		}
	}
	if harness == "codex" {
		if _, err = tx.Exec(`UPDATE cto SET active_model=? WHERE id=1`, model); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if harness == "codex" && len(models) > 0 && models[0].Harness == "codex" && models[0].Model == model {
		if err := d.writeCTOModelsSetting(ctx, models); err != nil {
			d.Logf("cto.codex model setting: %v", err)
		}
	}
	return nil
}

// codexCTOEvents reads the CTO's thread as the timeline: each user message and
// each answer. A read loads nothing on the app server.
func (d *Daemon) codexCTOEvents(ctx context.Context, index int) (protocol.CTOEvents, error) {
	out := protocol.CTOEvents{Messages: []json.RawMessage{}, Actions: []protocol.CTOAction{}}
	out.Model = d.codexCTOModel(ctx)
	if err := d.st.db.QueryRow(`SELECT graph_after FROM cto WHERE id=1`).Scan(&out.GraphAfter); err != nil {
		return out, err
	}
	thread, err := d.ctoConversation("codex")
	if err != nil {
		return out, err
	}
	if out.Actions, err = d.ctoActions(thread, "codex"); err != nil {
		return out, err
	}
	a := d.codexAdapter()
	if thread == "" || a == nil {
		return out, nil
	}
	rpc := a.client()
	if rpc == nil {
		if rpc, err = d.dialOwnerCodex(ctx); err != nil {
			return out, err
		}
		defer rpc.close()
	}
	raw, err := rpc.call(ctx, "thread/read", map[string]any{"threadId": thread, "includeTurns": true})
	if err != nil {
		return out, err
	}
	messages := codexThreadMessages(raw)
	out.Next = len(messages)
	if index < len(messages) {
		out.Messages = messages[index:]
	}
	return out, nil
}

// codexThreadMessages turns a thread/read answer into the timeline form the
// CTO screen reads: {"type":"user"|"assistant","text":...}.
func codexThreadMessages(raw json.RawMessage) []json.RawMessage {
	var read struct {
		Thread struct {
			Turns []struct {
				Items []struct {
					Type    string `json:"type"`
					Text    string `json:"text"`
					Content []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"content"`
				} `json:"items"`
			} `json:"turns"`
		} `json:"thread"`
	}
	out := []json.RawMessage{}
	if json.Unmarshal(raw, &read) != nil {
		return out
	}
	for _, turn := range read.Thread.Turns {
		for _, item := range turn.Items {
			kind, text := "", ""
			switch item.Type {
			case "userMessage":
				kind = "user"
				for _, c := range item.Content {
					text += c.Text
				}
			case "agentMessage":
				kind, text = "assistant", item.Text
			}
			if kind == "" || strings.TrimSpace(text) == "" {
				continue
			}
			b, _ := json.Marshal(map[string]any{"type": kind, "text": text})
			out = append(out, b)
		}
	}
	return out
}

// codexCTOEnterPlan is the command that shows the CTO's thread, as for any
// thread of the shared app server.
func (d *Daemon) codexCTOEnterPlan(ctx context.Context, bin string) (protocol.EnterPlan, error) {
	thread, _, err := d.codexCTOThread(ctx)
	if err != nil {
		return protocol.EnterPlan{}, err
	}
	plan := d.codexViewPlan(bin, protocol.StartedSession{NativeID: thread, Path: d.codexCTODir(), Hostname: d.hostName()})
	plan.Note = "Press ctrl+] to come back here; the CTO keeps running."
	return plan, nil
}
