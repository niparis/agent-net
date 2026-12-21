package gateway

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	dbmessages "github.com/niparis/agent-net/internal/db/messages"
	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	dbsettings "github.com/niparis/agent-net/internal/db/settings"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// The idle check (decision 0036). agent-net asks an idle agent with open work
// whether it is done, at most once per idle period. Slice 4 adds autonomy: a
// node whose setting is wake gets a continue message instead of a Needs you
// row, within its own daily cap and no-progress guard.
const (
	idleCheckAfter    = 20 * time.Minute
	idleCheckGrace    = 2 * time.Second
	idleCheckDailyCap = 6
	idleCheckBody     = "[agent-net] check: is your task done? Answer with agent_announce: done, more (one line), or blocked on X."
	idleCheckDay      = "2006-01-02"
	wakeDailyCap      = 6
	wakeReplyPrefix   = "[agent-net] continue: you said you have work left ("
)

type checkState struct {
	announcedAt int64
	fingerprint string
	active      int64
	waiting     bool
	more        int
	open        int
	msgs        int
	day         string
	count       int
	// taskHash is a short hash of the task the last check was about, or of
	// the "blocked" answer to it. The task text itself is never stored. It is
	// empty after "done" or "more" (the no-progress streak governs those) and
	// when the session had no task.
	taskHash string
	// The wake guard rails: today's count, the no-progress streak and the
	// progress markers of the last wake.
	wakeDay    string
	wakeCount  int
	wakeStreak int
	wakeOpen   int
	wakeMsgs   int
}

func (s *Store) readCheckState(id string) (checkState, error) {
	row, err := dbsessions.On(s.db).CheckState(stmtCtx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return checkState{}, nil
	}
	return checkState{
		active: row.CheckActive, waiting: row.CheckWaiting != 0, more: int(row.CheckMore), open: int(row.CheckOpen), msgs: int(row.CheckMsgs),
		day: row.CheckDay, count: int(row.CheckDayCount), taskHash: row.CheckTaskHash, announcedAt: row.CheckAnnouncedAt, fingerprint: row.CheckFingerprint,
		wakeDay: row.WakeDay, wakeCount: int(row.WakeDayCount), wakeStreak: int(row.WakeStreak), wakeOpen: int(row.WakeOpen), wakeMsgs: int(row.WakeMsgs),
	}, err
}

// checkOpenWork counts what an idle check treats as work left: requests it
// owes an answer, running workers it started, and a non-empty announced task.
// Answers "done" and "blocked" do not need another check. Counting either
// as work would wake a session after it has already said what stops it.
func checkOpenWork(a protocol.AgentView, workers int) int {
	n := workers
	if task := strings.TrimSpace(a.Profile.Task); task != "" {
		if kind, _ := parseCheckAnswer(task); kind != "done" && kind != "blocked" {
			n++
		}
	}
	for _, p := range a.Pending {
		if !p.Outgoing {
			n++
		}
	}
	return n
}

// checkTaskHash is the short fingerprint of a task text. An empty task has an
// empty hash, which never matches.
func checkTaskHash(task string) string {
	task = strings.TrimSpace(task)
	if task == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(task))
	return hex.EncodeToString(sum[:8])
}

// ownerBlockedSQL is true for a session that waits for its owner. A check asks
// a question the session cannot act on then, so none is sent and a pending one
// is retired. The statement takes the session id column as its text.
const ownerBlockedSQL = dbsessions.OwnerBlockedSQL

func (s *Store) ownerBlocked(id string) (bool, error) {
	return dbsessions.On(s.db).WaitsForOwner(stmtCtx, id)
}

func (s *Store) checkMessageCount(id string) (int, error) {
	return dbmessages.CountSessionMessages(s.db, id)
}

// agentNode is the graph node a session speaks for. It is the project the
// machine worked out from its folder, then any project the agent announced.
func agentNode(a protocol.AgentView) string { return projectOfSession(a) }

// agentAutonomy reads the node's effective autonomy rule. A missing or invalid
// stored value is off.
func (s *Store) agentAutonomy(a protocol.AgentView) (string, error) {
	node := agentNode(a)
	graph, err := s.Graph()
	if err != nil {
		return protocol.AutonomyOff, err
	}
	node = chartedProject(graph, node)
	snap, err := s.SettingsSnapshot()
	if err != nil {
		return protocol.AutonomyOff, err
	}
	return deliveryValue(snap, "charter.autonomy_mode", node)
}

// agentWakeOnMessage reads the node's effective wake_on_message setting. The
// default is on. Only an explicit off turns it off.
func (s *Store) agentWakeOnMessage(a protocol.AgentView) bool {
	node := agentNode(a)
	graph, err := s.Graph()
	if err != nil {
		return true
	}
	node = chartedProject(graph, node)
	snap, err := s.SettingsSnapshot()
	if err != nil {
		return true
	}
	e, err := snap.Resolve("charter.wake_on_message", settings.Where{Repo: node, Agent: a.AgentID})
	if err != nil {
		return true
	}
	var val string
	if json.Unmarshal(e.Value, &val) != nil {
		return true
	}
	return val != protocol.WakeOnMessageOff
}

func wakeBody(line string) string {
	return wakeReplyPrefix + protocol.NeutralizeMarkers(line) + "). Carry on, then answer the next check."
}

func (s *Store) ctoSessionID() string {
	// A store that cannot be read has no CTO to leave out.
	id, err := dbsettings.CTOSessionID(s.db)
	if err != nil {
		return ""
	}
	return id
}

func (s *Store) owningWorkerCount(id string) (int, error) {
	n, err := dbsessions.On(s.db).OwningWorkerCount(stmtCtx, id)
	return int(n), err
}

// checkIdle sends one check to each online session that has been idle long
// enough, has open work and has not been checked since its last activity.
func (s *Store) checkIdle() ([]protocol.Message, error) {
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	agents, err := s.Agents(protocol.QueryAgents{OnlineOnly: true})
	if err != nil {
		return nil, err
	}
	workers := map[string]int{}
	for _, a := range agents {
		if a.Online && a.Worker != nil {
			workers[a.Worker.Owner]++
		}
	}
	cto := s.ctoSessionID()
	prompted, err := s.loopPrompted()
	if err != nil {
		return nil, err
	}
	now := s.now()
	today := now.UTC().Format(idleCheckDay)
	var out []protocol.Message
	for _, a := range agents {
		if !a.Online || a.Worker != nil || protocol.IsOwner(a.Harness) || a.Harness == "cto" || a.SessionID == cto {
			continue
		}
		if a.Status != "idle" || a.LastActive == 0 || now.Sub(time.Unix(a.LastActive, 0)) < idleCheckAfter {
			continue
		}
		// A running standing loop prompts this session on its clock already.
		if prompted[a.SessionID] {
			continue
		}
		if a.Waiting != nil || a.Limited(now) {
			continue
		}
		if blocked, err := s.ownerBlocked(a.SessionID); err != nil {
			return nil, err
		} else if blocked {
			continue
		}
		// A running worker reports back to its caller when it hands back.
		if workers[a.SessionID] > 0 {
			continue
		}
		open := checkOpenWork(a, workers[a.SessionID])
		st, err := s.readCheckState(a.SessionID)
		if err != nil {
			return nil, err
		}
		if open == 0 {
			if st.more != 0 || st.open != 0 || st.msgs != 0 {
				if err := s.resetCheckProgress(a.SessionID); err != nil {
					return nil, err
				}
			}
			continue
		}
		// An announce answers for this state until the work changes.
		if st.fingerprint != "" && st.fingerprint == checkFingerprint(a, workers[a.SessionID]) {
			continue
		}
		// New work after an announce can re-arm the check without a turn.
		if a.LastActive <= st.active && (st.announcedAt == 0 || st.waiting) {
			continue
		}
		if st.more >= 2 {
			msgs, err := s.checkMessageCount(a.SessionID)
			if err != nil {
				return nil, err
			}
			if open == st.open && msgs == st.msgs {
				continue
			}
			st.more = 0
		}
		count := st.count
		if st.day != today {
			count = 0
		}
		// A session that was asked about this task today is not asked again
		// until the task text changes. Announcing the same task after the
		// answer is not new work. The daily cap below still applies.
		if hash := checkTaskHash(a.Profile.Task); st.fingerprint == "" && hash != "" && hash == st.taskHash && st.day == today {
			continue
		}
		if count >= idleCheckDailyCap {
			continue
		}
		m, err := s.storeCheck(a, today, count+1, st.more, now)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// loopPrompted is the set of sessions that a running standing loop prompts on
// its clock: the target loopTick picks for each node whose loop is running.
// The target is picked from every session, not only the online ones checkIdle
// loaded: loopTarget ranks an offline repo lead first, and loopTick may prompt
// that lead (waking it). Choosing from checkIdle's online list would name a
// different session. So this loads the full list again, and only while a loop
// is running.
func (s *Store) loopPrompted() (map[string]bool, error) {
	rows, err := s.loadLoops()
	if err != nil {
		return nil, err
	}
	var nodes []string
	for _, r := range rows {
		if r.every > 0 && r.paused == loopRunning {
			nodes = append(nodes, r.node)
		}
	}
	if len(nodes) == 0 {
		return nil, nil
	}
	agents, err := s.Agents(protocol.QueryAgents{})
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, node := range nodes {
		if target, ok := loopTarget(agents, node); ok {
			out[target.SessionID] = true
		}
	}
	return out, nil
}

// storeCheck writes the notification and its durable state together. The
// progress counters stay at the last "more" answer, so the next one can tell
// whether anything changed in between.
func (s *Store) storeCheck(a protocol.AgentView, day string, count, more int, now time.Time) (protocol.Message, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return protocol.Message{}, err
	}
	defer tx.Rollback()
	m := protocol.Message{ID: protocol.NewID("m"), ConversationID: protocol.NewID("c"),
		From: "agent-net", FromName: "agent-net", FromHarness: "agent-net", To: a.SessionID,
		Type: protocol.TypeNotification, Body: idleCheckBody,
		IdempotencyKey: fmt.Sprintf("check:%s:%s:%d", a.SessionID, day, count),
		CreatedAt:      now.UTC(), ExpiresAt: now.Add(protocol.DefaultTTL).UTC(), State: protocol.StateStored}
	if err = dbmessages.InsertNotification(tx, m); err != nil {
		return protocol.Message{}, err
	}
	if err = dbsessions.On(tx).MarkCheckSent(stmtCtx, dbsessions.MarkCheckSentParams{CheckActive: now.Add(idleCheckGrace).Unix(), CheckMore: int64(more),
		CheckDay: day, CheckDayCount: int64(count), CheckTaskHash: checkTaskHash(a.Profile.Task), ID: a.SessionID}); err != nil {
		return protocol.Message{}, err
	}
	s.event(tx, "msg.stored", "", m.From, m.ID, "type=notification by=agent-net check")
	if err = tx.Commit(); err != nil {
		return protocol.Message{}, err
	}
	s.logMessage(m)
	return m, nil
}

// parseCheckAnswer reads the words agent-net asks for at the start of the next
// announce. Anything else is no answer: unknown, never no.
func parseCheckAnswer(task string) (kind, line string) {
	t := strings.TrimSpace(task)
	lower := strings.ToLower(t)
	boundary := func(rest string) bool {
		if rest == "" {
			return true
		}
		r := []rune(rest)[0]
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}
	tail := func(prefix int) string {
		rest := strings.TrimSpace(t[prefix:])
		rest = strings.TrimSpace(strings.TrimLeft(rest, ":-"))
		return protocol.CleanWaitingText(rest)
	}
	switch {
	case strings.HasPrefix(lower, "done") && boundary(t[4:]):
		return "done", ""
	case strings.HasPrefix(lower, "more") && boundary(t[4:]):
		return "more", tail(4)
	case strings.HasPrefix(lower, "blocked on") && boundary(t[len("blocked on"):]):
		return "blocked", tail(len("blocked on"))
	case strings.HasPrefix(lower, "blocked") && boundary(t[len("blocked"):]):
		return "blocked", tail(len("blocked"))
	}
	return "", ""
}

func (s *Store) resetCheckProgress(sessionID string) error {
	return dbsessions.On(s.db).ResetCheckProgress(stmtCtx, sessionID)
}

// answerCheck acts on the next announce after a check. It runs for every
// announce; only a session with a check waiting is affected.
func (s *Store) answerCheck(sessionID, task string, reported *protocol.Waiting) error {
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	q := dbsessions.On(s.db)
	row, err := q.CheckAnswerState(stmtCtx, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	name, node := row.Name, row.NodeID
	st := checkState{
		active: row.CheckActive, more: int(row.CheckMore), open: int(row.CheckOpen), msgs: int(row.CheckMsgs), day: row.CheckDay, count: int(row.CheckDayCount),
		wakeDay: row.WakeDay, wakeCount: int(row.WakeDayCount), wakeStreak: int(row.WakeStreak), wakeOpen: int(row.WakeOpen), wakeMsgs: int(row.WakeMsgs),
	}
	if row.CheckWaiting == 0 {
		if st.more != 0 || st.open != 0 || st.msgs != 0 {
			return s.resetCheckProgress(sessionID)
		}
		return nil
	}
	kind, line := parseCheckAnswer(task)
	now := s.now()
	active := now.Add(idleCheckGrace).Unix()
	if kind == "" {
		return q.ClearCheckWaiting(stmtCtx, sessionID)
	}
	name = protocol.CleanWaitingText(name)
	if name == "" {
		name = sessionID
	}
	switch kind {
	case "done":
		if err = q.AnswerCheckDone(stmtCtx, dbsessions.AnswerCheckDoneParams{CheckActive: active, ID: sessionID}); err != nil {
			return err
		}
	case "more":
		a, ok, err := s.Agent(sessionID)
		if err != nil {
			return err
		}
		if ok {
			one := []protocol.AgentView{a}
			if err := s.applyPending(one); err != nil {
				return err
			}
			a = one[0]
		}
		workers := 0
		if ok {
			workers, err = s.owningWorkerCount(sessionID)
			if err != nil {
				return err
			}
		}
		open := checkOpenWork(a, workers)
		msgs, err := s.checkMessageCount(sessionID)
		if err != nil {
			return err
		}
		streak := st.more + 1
		if st.more > 0 && (open != st.open || msgs != st.msgs) {
			streak = 1
		}
		autonomy := protocol.AutonomyOff
		online := false
		if ok {
			autonomy, err = s.agentAutonomy(a)
			if err != nil {
				return err
			}
			online = a.Online
		}
		today := now.UTC().Format(idleCheckDay)
		wakeDay, wakeCount, wakeStreak := st.wakeDay, st.wakeCount, st.wakeStreak
		if wakeDay != today {
			wakeCount = 0
		}
		wake, stopRow, fallbackRow := false, false, false
		if autonomy == protocol.AutonomyWake && online {
			// Progress since the last wake resets the no-progress streak.
			if wakeStreak > 0 && (open != st.wakeOpen || msgs != st.wakeMsgs) {
				wakeStreak = 0
			}
			switch {
			case wakeStreak >= 2:
				// Two wakes with no progress stopped the waking. The one row
				// was left when the second wake went out.
			case wakeCount >= wakeDailyCap:
				fallbackRow = true
			default:
				wake = true
				wakeStreak++
				wakeCount++
				wakeDay = today
				stopRow = wakeStreak >= 2
			}
		} else if autonomy != protocol.AutonomyWake {
			fallbackRow = true
		}
		var m protocol.Message
		if wake {
			m = protocol.Message{ID: protocol.NewID("m"), ConversationID: protocol.NewID("c"),
				From: "agent-net", FromName: "agent-net", FromHarness: "agent-net", To: sessionID,
				Type: protocol.TypeNotification, Body: wakeBody(line),
				IdempotencyKey: fmt.Sprintf("wake:%s:%s:%d", sessionID, today, wakeCount),
				CreatedAt:      now.UTC(), ExpiresAt: now.Add(protocol.DefaultTTL).UTC(), State: protocol.StateStored}
		}
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if wake {
			if err = dbmessages.InsertNotification(tx, m); err != nil {
				return err
			}
			s.event(tx, "msg.stored", "", m.From, m.ID, "type=notification by=agent-net wake")
		}
		wakeOpen, wakeMsgs := st.wakeOpen, st.wakeMsgs
		if wake {
			wakeOpen, wakeMsgs = open, msgs
		}
		// The task the session answered "more" about is remembered like a
		// "blocked" answer: the same line is not checked again today. A wake
		// session is the exception: its check makes the wake, so the
		// no-progress streak decides there, as before.
		moreHash := checkTaskHash(task)
		if autonomy == protocol.AutonomyWake {
			moreHash = ""
		}
		if err = dbsessions.On(tx).AnswerCheckMore(stmtCtx, dbsessions.AnswerCheckMoreParams{CheckActive: active, CheckMore: int64(streak),
			CheckOpen: int64(open), CheckMsgs: int64(msgs), CheckTaskHash: moreHash, ID: sessionID}); err != nil {
			return err
		}
		if wake || st.wakeDay != "" {
			if err = dbsessions.On(tx).SetWakeCounters(stmtCtx, dbsessions.SetWakeCountersParams{WakeDay: wakeDay, WakeDayCount: int64(wakeCount),
				WakeStreak: int64(wakeStreak), WakeOpen: int64(wakeOpen), WakeMsgs: int64(wakeMsgs), ID: sessionID}); err != nil {
				return err
			}
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		if wake {
			s.logMessage(m)
		}
		if stopRow {
			if err = s.checkInboxItem(sessionID, node, name+" was woken twice with no progress"); err != nil {
				return err
			}
		}
		if fallbackRow {
			text := name + " stopped with work left"
			if line != "" {
				text += ": " + line
			}
			if err = s.checkInboxItem(sessionID, node, text); err != nil {
				return err
			}
		}
	case "blocked":
		if err = q.AnswerCheckBlocked(stmtCtx, dbsessions.AnswerCheckBlockedParams{CheckActive: active, CheckTaskHash: checkTaskHash(task), ID: sessionID}); err != nil {
			return err
		}
		text := name + " is blocked"
		if line != "" {
			text += " on " + line
		}
		if err = s.checkInboxItem(sessionID, node, text); err != nil {
			return err
		}
	}
	return nil
}

// checkInboxItem logs an idle-check notice (decision 0196).
func (s *Store) checkInboxItem(sessionID, node, text string) error {
	s.logf("idle_check.notice", "session", sessionID, "node", node, "text", protocol.NeutralizeMarkers(text))
	return nil
}

// checkCounts adds the idle check figures to the operator counts.
func (s *Store) checkCounts(c *protocol.SessionCounts) error {
	n, err := dbmessages.CountChecksSent(s.db)
	if err != nil {
		return err
	}
	c.ChecksSent = n
	wakes, err := dbsessions.On(s.db).WakeCountOn(stmtCtx, s.now().UTC().Format(idleCheckDay))
	c.WakeUpsToday = int(wakes)
	return err
}

// checkFingerprint keeps task content out of durable check state. Only the
// owed request count matters; outgoing requests are somebody else's work.
func checkFingerprint(a protocol.AgentView, workers int) string {
	owed := 0
	for _, p := range a.Pending {
		if !p.Outgoing {
			owed++
		}
	}
	waitingState := protocol.CleanWaiting(a.Waiting)
	if waitingState != nil {
		copy := *waitingState
		copy.Since = 0
		waitingState = &copy
	}
	waiting, _ := json.Marshal(waitingState)
	return checkTaskHash(fmt.Sprintf("%s:%s:%d:%d", checkTaskHash(a.Profile.Task), waiting, owed, workers))
}

func (s *Store) recordCheckAnnounce(id string, waiting *protocol.Waiting) error {
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	a, ok, err := s.Agent(id)
	if err != nil || !ok {
		return err
	}
	a.Waiting = protocol.CleanWaiting(waiting)
	agents := []protocol.AgentView{a}
	if err := s.applyPending(agents); err != nil {
		return err
	}
	workers, err := s.owningWorkerCount(id)
	if err != nil {
		return err
	}
	return dbsessions.On(s.db).RecordCheckAnnounce(stmtCtx, dbsessions.RecordCheckAnnounceParams{
		CheckAnnouncedAt: s.now().UnixNano(), CheckFingerprint: checkFingerprint(agents[0], workers), ID: id})
}
