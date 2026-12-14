package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

type antigravityEvent struct {
	ConversationID string    `json:"conversationId"`
	WorkspacePaths []string  `json:"workspacePaths"`
	Event          string    `json:"event"`
	Time           time.Time `json:"time"`
	FullyIdle      bool      `json:"fullyIdle"`
	StartRef       string    `json:"startRef,omitempty"`
	// LastUserInput is the last user turn of the conversation, as agy reports
	// it on every hook. It is read once for the owner's words and never kept
	// in agyEvents (agy_owner_words.go).
	LastUserInput string `json:"lastUserInput,omitempty"`
	Started       bool   `json:"-"`
	PID           int    `json:"-"`
	ProcessStart  string `json:"-"`
	// Claimed is when agent-net took the idle prompt (agyTurnStarted). A
	// claim whose turn shows no hook for agyTurnConfirm is checked on the
	// pane (checkTurn). It is not saved: after a restart Time counts.
	Claimed time.Time `json:"-"`
	// Found marks a record discovery made with no hook (agy_discover.go), so
	// its state is a guess a resume may correct. It is not saved.
	Found bool `json:"-"`
}

func (d *Daemon) recordAntigravity(raw json.RawMessage) error {
	var e antigravityEvent
	if err := json.Unmarshal(raw, &e); err != nil {
		return err
	}
	if e.ConversationID == "" || len(e.ConversationID) > 256 {
		return errors.New("invalid conversation ID")
	}
	switch e.Event {
	case "SessionStart", "PreInvocation", "Stop":
	default:
		return errors.New("invalid event")
	}
	e.Time = time.Now()
	e.LastUserInput = ""
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.agyEvents == nil {
		d.agyEvents = make(map[string]antigravityEvent)
	}
	old := d.agyEvents[e.ConversationID]
	if e.Event == "SessionStart" {
		e.Started = true
	} else {
		e.Started, e.PID, e.ProcessStart = old.Started, old.PID, old.ProcessStart
		if old.Started {
			e.WorkspacePaths = old.WorkspacePaths
		}
		if e.StartRef == "" {
			e.StartRef = old.StartRef
		}
	}
	d.agyEvents[e.ConversationID] = e
	return nil
}

// antigravityHook records the hook and returns only messages addressed to the
// discovered process. An unrelated local process cannot drain its queue.
// antigravityHook is also used by in-process callers that accept the reply
// directly. The local socket path confirms only after writing its response.
func (d *Daemon) antigravityHook(raw json.RawMessage, pid int) (map[string]any, error) {
	reply, err := d.prepareAntigravityHook(raw, pid)
	if err != nil {
		return nil, err
	}
	reply.confirm(nil)
	return reply.value, nil
}

type agyHookReply struct {
	value    map[string]any
	daemon   *Daemon
	messages []protocol.Message
	// typed are the messages typed into the idle pane whose turn this hook
	// shows. They reached agy as typed text, not in this reply.
	typed []string
	// charter records the charter this reply carries, once it is written.
	charter func()
}

func (r *agyHookReply) confirm(writeErr error) {
	if writeErr == nil && r.charter != nil {
		r.charter()
	}
	r.confirmTyped()
	if len(r.messages) == 0 {
		return
	}
	// Save the result before returning, but do not hold up the hook for the
	// network receipt. Stop waits for the background update.
	for _, m := range r.messages {
		var err error
		if writeErr == nil {
			err = r.daemon.st.markDelivered(m.ID)
		} else {
			err = r.daemon.st.markDeliveryUnconfirmed(m.ID)
		}
		state, detail := protocol.StateDelivered, "Antigravity hook"
		if writeErr != nil {
			state, detail = protocol.StateFailed, "write failed after connecting; the message may have arrived: "+writeErr.Error()
		}
		if err != nil {
			state, detail = protocol.StateFailed, "may have arrived: cannot save hook delivery result: "+err.Error()
		}
		r.daemon.releaseDelivery(m.ID)
		r.daemon.goBackground(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			r.daemon.sendUpdate(ctx, m.ID, state, detail)
		})
	}
}

// confirmTyped records the typed messages as delivered. The hook of their
// turn arrived, so agy took them whatever happens to this reply.
func (r *agyHookReply) confirmTyped() {
	for _, id := range r.typed {
		state, detail := protocol.StateDelivered, "typed into herdr"
		if err := r.daemon.st.markDelivered(id); err != nil {
			state, detail = protocol.StateFailed, "may have arrived: cannot save the typed delivery: "+err.Error()
		}
		if err := r.daemon.st.dropAgyTyped(id); err != nil {
			r.daemon.Logf("agy: cannot forget typed message %s: %v", id, err)
		}
		r.daemon.goBackground(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			r.daemon.sendUpdate(ctx, id, state, detail)
		})
	}
}

func (d *Daemon) prepareAntigravityHook(raw json.RawMessage, pid int) (*agyHookReply, error) {
	var e antigravityEvent
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, err
	}
	// The charter comes from the gateway, so it is read before the adapter lock.
	// Nothing is recorded here: the send is recorded once the reply is written.
	var plan charterPlan
	if e.Event == "PreInvocation" && !d.agyWorkerConversation(e.ConversationID) {
		plan = d.agyTurnPlan(e.ConversationID)
	}
	a, _ := d.adapters["agy"].(*agyAdapter)
	if a != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
	}
	d.mu.Lock()
	old := d.agyEvents[e.ConversationID]
	d.mu.Unlock()
	if old.Started && !pidChain(pid)[old.PID] && agyProcess(old.PID) && !d.agyTakesOver(e, pid, old.WorkspacePaths) {
		return &agyHookReply{value: map[string]any{}}, nil
	}
	if err := d.recordAntigravity(raw); err != nil {
		return nil, err
	}
	d.mu.Lock()
	current := d.agyEvents[e.ConversationID]
	d.mu.Unlock()
	// agy runs SessionStart only on the first prompt of a process. A turn hook
	// from a process the daemon has no live record of (it began before the
	// plugin was enabled, or its record was lost) is checked the same way.
	// A live recorded process with another chain returned above.
	if e.Event == "SessionStart" || !current.Started || !pidChain(pid)[current.PID] {
		paths := e.WorkspacePaths
		if len(paths) == 0 {
			paths = current.WorkspacePaths
		}
		root := agyAncestor(pid)
		if root == 0 || agyRefusesFolder(root, paths) || d.workerForPeer(root) != nil || d.agyWorkerConversation(e.ConversationID) {
			root = 0
		}
		d.mu.Lock()
		current.PID = root
		current.ProcessStart = agyProcessStart(root)
		current.Started = root != 0 && current.ProcessStart != ""
		current.WorkspacePaths = paths
		d.agyEvents[e.ConversationID] = current
		d.mu.Unlock()
		if !current.Started && e.Event != "SessionStart" {
			// A hook that fails these checks cannot receive messages.
			return &agyHookReply{value: map[string]any{}}, nil
		}
	}
	if a == nil {
		return &agyHookReply{value: map[string]any{}}, nil
	}
	if current.Started && pidChain(pid)[current.PID] {
		d.noteAgyHolder(e.ConversationID, current.proc(), current.Time)
		a.noteOwnerInput(e.ConversationID, e.LastUserInput)
	}
	a.wake()
	return a.takeHook(e, pid, plan), nil
}

// agySessionID is the gateway session ID of an interactive agy conversation, or
// "" when the daemon has not registered it.
func (d *Daemon) agySessionID(conversation string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if ls := d.sessions[key("agy", conversation)]; ls != nil {
		return ls.sessionID
	}
	return ""
}

// agyTurnPlan is what an agy turn sends of its session's charter: the full
// charter on the first turn, then only what changed, as the Claude Code hook
// sends it. Nothing when the session is unknown or the charter cannot be read.
func (d *Daemon) agyTurnPlan(conversation string) charterPlan {
	sid := d.agySessionID(conversation)
	if sid == "" {
		return charterPlan{}
	}
	charter, notes, ok := d.agyCharterRead(sid)
	if !ok {
		return charterPlan{}
	}
	return d.charterSends.planSend(sid, charter, notes)
}

// withCharterStep puts a session's charter in front of a reply's steps. agy
// reads no charter text except its start instructions, so the charter reaches an
// agy turn as a user message at the turn's start, the place a waiting message
// goes too. The charter is recorded as sent only when the reply is written.
func withCharterStep(reply *agyHookReply, plan charterPlan, d *Daemon) *agyHookReply {
	steps := []map[string]string{{"userMessage": plan.text}}
	if existing, ok := reply.value["injectSteps"].([]map[string]string); ok {
		steps = append(steps, existing...)
	}
	reply.value["injectSteps"] = steps
	reply.charter = func() {
		write := d.charterSends.record(plan)
		write()
	}
	return reply
}

// agyCharterBudget bounds the charter read of an agy turn. The hook runner
// waits five seconds for the daemon, and a slow gateway must not hold the turn
// that long. A turn that misses the charter sends it on the next turn.
const agyCharterBudget = time.Second

// agyCharterRead is the charter and the notes of a session, as a turn reads them
// through the cached policy answer. ok is false when the gateway cannot answer
// in time. It takes no daemon lock: the gateway call must not run under one.
func (d *Daemon) agyCharterRead(sid string) (charter, notes string, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), agyCharterBudget)
	defer cancel()
	got, ok := d.policyOf(ctx, sid)
	if !ok {
		return "", "", false
	}
	return got.Charter, got.Notes, true
}
