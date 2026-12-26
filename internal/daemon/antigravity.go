package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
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
	// StartAnchored marks a conversation claimed via an open start_ref when
	// agyAncestor returned 0 (for example on macOS). Liveness uses the anchor
	// PID if one was found without requiring agyProcess(PID).
	StartAnchored bool `json:"-"`
	// Claimed is when agent-net took the idle prompt (agyTurnStarted). A
	// claim whose turn shows no hook for agyTurnConfirm is checked on the
	// pane (checkTurn). It is not saved: after a restart Time counts.
	Claimed time.Time `json:"-"`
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
		e.Started, e.PID, e.ProcessStart, e.StartAnchored = old.Started, old.PID, old.ProcessStart, old.StartAnchored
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

func (d *Daemon) logAgyHook(event string, pid, root int, startRef, convID, outcome, reason, chain string) {
	if event == "" {
		event = "unknown"
	}
	msg := "agy hook: event=" + event
	msg += " pid=" + strconv.Itoa(pid) + " root=" + strconv.Itoa(root)
	if startRef != "" {
		msg += " start_ref=true ref=" + startRef
	} else {
		msg += " start_ref=false"
	}
	if convID != "" {
		msg += " conv=true conv_id=" + convID
	} else {
		msg += " conv=false"
	}
	msg += " outcome=" + outcome
	if reason != "" {
		msg += " reason=" + strconv.Quote(reason)
	}
	if chain != "" {
		msg += " chain=" + chain
	}
	d.Logf("%s", msg)
}

func (d *Daemon) prepareAntigravityHook(raw json.RawMessage, pid int) (*agyHookReply, error) {
	var e antigravityEvent
	logEvent, logStartRef, logConv, logOutcome, logReason, logChain := "", "", "", "skipped", "", ""
	logRoot := 0
	shouldLog := true
	defer func() {
		if shouldLog {
			d.logAgyHook(logEvent, pid, logRoot, logStartRef, logConv, logOutcome, logReason, logChain)
		}
	}()
	if err := json.Unmarshal(raw, &e); err != nil {
		logReason = "bad json: " + err.Error()
		return nil, err
	}
	logEvent, logStartRef, logConv = e.Event, e.StartRef, e.ConversationID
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
	sameStart := old.StartAnchored && old.StartRef != "" && e.StartRef == old.StartRef
	if old.Started && !pidChain(pid)[old.PID] && !sameStart && agyProcess(old.PID) && !d.agyTakesOver(e, pid, old.WorkspacePaths) {
		logRoot = old.PID
		logReason = "another live agy process owns this conversation"
		return &agyHookReply{value: map[string]any{}}, nil
	}
	if err := d.recordAntigravity(raw); err != nil {
		logReason = err.Error()
		return nil, err
	}
	d.mu.Lock()
	current := d.agyEvents[e.ConversationID]
	d.mu.Unlock()
	logStartRef, logRoot = current.StartRef, current.PID
	// agy runs SessionStart only on the first prompt of a process. A turn hook
	// from a process the daemon has no live record of (it began before the
	// plugin was enabled, or its record was lost) is checked the same way.
	// A live recorded process with another chain returned above.
	anchoredNote := ""
	if e.Event == "SessionStart" || !current.Started || !pidChain(pid)[current.PID] {
		paths := e.WorkspacePaths
		if len(paths) == 0 {
			paths = current.WorkspacePaths
		}
		if len(paths) == 0 && old.StartAnchored {
			paths = old.WorkspacePaths
		}
		root := agyAncestor(pid)
		matchedRef := ""
		if root != 0 {
			matchedRef = d.agyStartRefByRoot(root)
		} else {
			logChain = agyProcessParentChain(pid, 6)
		}
		startFound, startClosed, startBound := d.agyStartState(current.StartRef)
		openStart := startFound && !startClosed && e.ConversationID != ""
		sameAnchored := old.StartAnchored && current.StartRef != "" && current.StartRef == old.StartRef &&
			(old.PID <= 1 || old.ProcessStart == "" || agyProcessStart(old.PID) == old.ProcessStart)
		if root == 0 && (openStart || sameAnchored) && !d.agyWorkerConversation(e.ConversationID) {
			startPath := d.agyStartPath(current.StartRef)
			if len(paths) == 0 && startPath != "" {
				paths = []string{startPath}
			}
			anchorPID := 0
			if sameAnchored && old.PID > 1 {
				anchorPID = old.PID
			} else if ap := d.agyStartAnchorPID(current.StartRef); ap > 1 {
				anchorPID = ap
			} else if hp := agyHookParent(pid); hp > 1 {
				anchorPID = hp
			}
			if anchorPID > 1 && d.workerForPeer(anchorPID) != nil {
				anchorPID = 0
			}
			anchorStart := ""
			if anchorPID > 1 {
				anchorStart = agyProcessStart(anchorPID)
				if anchorStart == "" {
					anchorPID = 0
				}
			}
			if sameAnchored && old.PID == anchorPID && anchorStart == "" && old.ProcessStart != "" {
				anchorStart = old.ProcessStart
			}
			d.mu.Lock()
			current.PID = anchorPID
			current.ProcessStart = anchorStart
			current.Started = true
			current.StartAnchored = true
			current.WorkspacePaths = paths
			d.agyEvents[e.ConversationID] = current
			d.mu.Unlock()
			logRoot, logStartRef = current.PID, current.StartRef
			anchoredNote = " (start_ref anchor, no agy ancestor)"
			if openStart {
				cwd := agyHookFolder(paths)
				if anchorPID > 1 {
					if read := agyFolderRead(anchorPID); read != "" && agyInWorkspaces(read, paths) != "" {
						cwd = agyInWorkspaces(read, paths)
					}
				}
				if cwd == "" {
					cwd = startPath
				}
				d.claimAgyStart(current.StartRef, e.ConversationID, cwd)
			} else if startFound && startClosed && startBound != "" && startBound != e.ConversationID {
				logReason = "start already bound to another conversation"
			}
		} else {
			// A later PreInvocation or Stop without workspacePaths must not force
			// root=0 when the process already matches an active start's rootPID.
			if len(paths) == 0 && matchedRef != "" {
				if sp := d.agyStartPath(matchedRef); sp != "" {
					paths = []string{sp}
				}
			}
			skipWhy := ""
			switch {
			case root == 0:
				skipWhy = "no agy ancestor"
			case !(len(paths) == 0 && matchedRef != "") && agyRefusesFolder(root, paths):
				skipWhy = "workspacePaths mismatch"
				root = 0
			case d.workerForPeer(root) != nil:
				skipWhy = "worker process"
				root = 0
			case d.agyWorkerConversation(e.ConversationID):
				skipWhy = "worker conversation"
				root = 0
			}
			if current.StartRef == "" && root != 0 {
				current.StartRef = matchedRef
			}
			procStart := ""
			if root != 0 {
				procStart = agyProcessStart(root)
			}
			if skipWhy == "" && procStart == "" {
				skipWhy = "missing process start time"
			}
			d.mu.Lock()
			current.PID = root
			current.ProcessStart = procStart
			current.Started = root != 0 && procStart != ""
			current.StartAnchored = false
			current.WorkspacePaths = paths
			d.agyEvents[e.ConversationID] = current
			d.mu.Unlock()
			logRoot, logStartRef = current.PID, current.StartRef
			if !current.Started {
				logReason = skipWhy
				shouldLog = skipWhy != "worker process" && skipWhy != "worker conversation"
				if e.Event != "SessionStart" {
					// A hook that fails these checks cannot receive messages.
					return &agyHookReply{value: map[string]any{}}, nil
				}
			}
		}
	} else if current.StartRef == "" && current.PID != 0 {
		// Retry start binding on every subsequent hook: MCP hello can arrive
		// after SessionStart and record rootPID later.
		if ref := d.agyStartRefByRoot(current.PID); ref != "" {
			d.mu.Lock()
			current.StartRef = ref
			d.agyEvents[e.ConversationID] = current
			d.mu.Unlock()
			logStartRef = ref
		}
	}
	if current.Started {
		found, closed, bound := d.agyStartState(current.StartRef)
		switch {
		case found && closed && bound == e.ConversationID:
			logOutcome, logReason = "claimed", "conversation bound to start"+anchoredNote
		case current.StartAnchored && current.StartRef != "" && found:
			logOutcome, logReason = "claimed", "conversation anchored by start_ref"+anchoredNote
		case found && !closed:
			logOutcome, logReason = "waiting", "pending refresh to claim start"
		case current.StartRef == "":
			logOutcome, logReason = "waiting", "no start_ref"
			shouldLog = e.Event == "SessionStart"
		default:
			logOutcome, logReason = "waiting", "start_ref not active"
			shouldLog = false
		}
	}
	if a == nil {
		if current.Started {
			logOutcome, logReason = "skipped", "no agy adapter"
			shouldLog = true
		}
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
	charter, ok := d.agyCharterRead(sid)
	if !ok {
		return charterPlan{}
	}
	return d.charterSends.planSend(sid, charter)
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

// agyCharterRead reads the charter of a session as a turn sees it
// through the cached policy answer. ok is false when the gateway cannot answer
// in time. It takes no daemon lock: the gateway call must not run under one.
func (d *Daemon) agyCharterRead(sid string) (charter string, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), agyCharterBudget)
	defer cancel()
	got, ok := d.policyOf(ctx, sid)
	if !ok {
		return "", false
	}
	return got.Charter, true
}
