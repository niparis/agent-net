package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	storedb "github.com/niparis/agent-net/internal/db"
	dbmessages "github.com/niparis/agent-net/internal/db/messages"
	dborg "github.com/niparis/agent-net/internal/db/org"
	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	dbworkers "github.com/niparis/agent-net/internal/db/workers"
	"github.com/niparis/agent-net/internal/protocol"
)

// Standing loops (decision 0094). A node whose loop.every setting is set has
// its lead agent woken on a clock and asked to keep working toward the node's
// purpose. The expiry loop runs loopTick once a minute. One query finds every
// node with a loop; with no loop set the tick does nothing else.
//
// The safety stops reuse the autonomy wake rules: the day's cap is the same 6
// wakes of a session a day, counted in the sessions wake columns with the idle-check
// wakes, and two ticks in a row with no progress pause the loop. Progress is a
// new announce, a new message, or a change in open work.

// loopRow is a node's loop: the setting and the stored state.
type loopRow struct {
	node        string
	level       string
	every       time.Duration
	everyText   string
	prompt      string
	mode        string
	plan        string
	has         bool
	sentAt      int64
	startedAt   int64
	lastAt      int64
	sessionID   string
	day         string
	dayTicks    int
	dayProgress int
	streak      int
	lastOpen    int
	lastMsgs    int
	announced   bool
	awaiting    bool
	counted     bool
	paused      int
	lastResult  string
}

// Why a loop is paused. A cap pause ends with the day; the other waits for
// the owner.
const (
	loopRunning  = 0
	loopNoMoving = 1
	loopCapped   = 2
)

// loopTables are the tables loadLoops reads. Keep it equal to the query of
// dbsessions.Loops.
var loopTables = []string{"setting_values", "agent_loops"}

// loadLoops reads every node with a loop setting, and every stored loop whose
// setting is gone.
func (s *Store) loadLoops() ([]loopRow, error) {
	return s.loadLoopsCtx(context.Background())
}

// loadLoopsCtx is loadLoops inside a read that ctx records.
func (s *Store) loadLoopsCtx(ctx context.Context) ([]loopRow, error) {
	stored, err := dbsessions.Loops(storedb.ForRead(ctx, s.db))
	if err != nil {
		return nil, err
	}
	var out []loopRow
	for _, l := range stored {
		r := loopRow{node: l.Node, level: l.Level, has: l.Stored, startedAt: l.StartedAt, lastAt: l.LastAt, sentAt: l.SentAt,
			sessionID: l.SessionID, day: l.Day, dayTicks: l.DayTicks, dayProgress: l.DayProgress, streak: l.Streak,
			lastOpen: l.LastOpen, lastMsgs: l.LastMsgs, announced: l.Announced, awaiting: l.Awaiting, counted: l.Counted,
			paused: l.Paused, lastResult: l.LastResult}
		var text string
		if json.Unmarshal([]byte(l.Every), &text) == nil {
			if d, err := time.ParseDuration(strings.TrimSpace(text)); err == nil && d > 0 {
				r.every, r.everyText = d, strings.TrimSpace(text)
			}
		}
		var p string
		if json.Unmarshal([]byte(l.Prompt), &p) == nil {
			r.prompt = p
		}
		if json.Unmarshal([]byte(l.Mode), &p) == nil && p == protocol.LoopModeOnChange {
			r.mode = p
		}
		if json.Unmarshal([]byte(l.Plan), &p) == nil && protocol.ValidateNodeSetting(protocol.SettingLoopPlan, p) == nil {
			r.plan = p
		}
		out = append(out, r)
	}
	return out, nil
}

func (r loopRow) next() int64 {
	if r.every <= 0 {
		return 0
	}
	base := max(r.lastAt, r.startedAt)
	return base + int64(r.every/time.Second)
}

// view is the row as the Graph card and the CTO read it. Ticks and progress
// count the current day only.
func (r loopRow) view(today string) *protocol.LoopView {
	v := &protocol.LoopView{Every: r.everyText, Mode: r.mode, Plan: r.plan, LastTick: r.lastAt, NextTick: r.next(), Paused: r.paused != loopRunning, LastResult: r.lastResult}
	if r.day == today {
		v.TicksToday, v.ProgressToday = r.dayTicks, r.dayProgress
	}
	if v.Paused {
		v.NextTick = 0
	}
	return v
}

// loopViews returns the loop of each node that has one, by node name. It is
// one query and, with no loop set, one empty result.
func (s *Store) loopViews(ctx context.Context) (map[string]*protocol.LoopView, error) {
	rows, err := s.loadLoopsCtx(ctx)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	today := s.now().UTC().Format(idleCheckDay)
	out := map[string]*protocol.LoopView{}
	for _, r := range rows {
		if r.every > 0 {
			out[r.node] = r.view(today)
		}
	}
	return out, nil
}

func (s *Store) applyLoops(ctx context.Context, agents []protocol.AgentView) error {
	rows, err := s.loadLoopsCtx(ctx)
	if err != nil || len(rows) == 0 {
		return err
	}
	today := s.now().UTC().Format(idleCheckDay)
	views := make(map[string]*protocol.LoopView, len(rows))
	sessions := make(map[string]*protocol.LoopView, len(rows))
	for _, r := range rows {
		if r.every <= 0 {
			continue
		}
		v := r.view(today)
		views[r.node] = v
		if r.sessionID != "" {
			sessions[r.sessionID] = v
		}
	}
	targets := loopTargetSessions(agents, rows)
	for i := range agents {
		agents[i].LoopTarget = targets[agents[i].SessionID]
		if agents[i].Worker == nil {
			if v, ok := views[agents[i].AgentID]; ok {
				agents[i].Loop = v
			} else if v, ok := sessions[agents[i].SessionID]; ok {
				agents[i].Loop = v
			} else if agents[i].RepoLead {
				agents[i].Loop = views[nodeName(agents[i])]
			}
		}
	}
	return nil
}

func loopTargetSessions(agents []protocol.AgentView, rows []loopRow) map[string]bool {
	targets := make(map[string]bool, len(rows))
	for _, r := range rows {
		if r.every <= 0 {
			continue
		}
		if target, ok := loopTargetForRow(agents, r); ok {
			targets[target.SessionID] = true
		}
	}
	return targets
}

// loopTargetForRow selects the same session the tick sender will wake.
func loopTargetForRow(agents []protocol.AgentView, r loopRow) (protocol.AgentView, bool) {
	if r.level != "agent" {
		return loopTarget(agents, r.node)
	}
	var leadSession string
	for _, a := range agents {
		if a.AgentID == r.node && a.AgentLeadSession != "" {
			leadSession = a.AgentLeadSession
			break
		}
	}
	return agentLoopTarget(agents, leadSession)
}

func agentLoopTarget(agents []protocol.AgentView, leadSession string) (protocol.AgentView, bool) {
	if leadSession == "" {
		return protocol.AgentView{}, false
	}
	for _, a := range agents {
		if a.SessionID == leadSession && a.Worker == nil && !protocol.IsOwner(a.Harness) && a.Harness != "cto" && a.Harness != "bot" {
			return a, true
		}
	}
	return protocol.AgentView{}, false
}

func (s *Store) applyLoopsToGraph(ctx context.Context, g *protocol.Graph) error {
	views, err := s.loopViews(ctx)
	if err != nil || len(views) == 0 {
		return err
	}
	for i := range g.Nodes {
		if v, ok := views[g.Nodes[i].Name]; ok {
			g.Nodes[i].Loop = v
		}
	}
	return nil
}

// loopTarget picks the session a tick goes to: the repo lead, else the most
// recent live session. Workers, owners and the CTO are never targets.
func loopTarget(agents []protocol.AgentView, node string) (protocol.AgentView, bool) {
	var c []protocol.AgentView
	for _, a := range agents {
		if a.Worker != nil || protocol.IsOwner(a.Harness) || a.Harness == "cto" || a.Harness == "bot" || nodeName(a) != node {
			continue
		}
		c = append(c, a)
	}
	if len(c) == 0 {
		return protocol.AgentView{}, false
	}
	sort.SliceStable(c, func(i, j int) bool {
		if c[i].RepoLead != c[j].RepoLead {
			return c[i].RepoLead
		}
		if c[i].Online != c[j].Online {
			return c[i].Online
		}
		return c[i].LastActive > c[j].LastActive
	})
	return c[0], true
}

// loopTickResult is what the gateway must still do after a tick: dispatch the
// message, which wakes an offline session.
type loopTickResult struct {
	Node    string
	Outcome string
	Message *protocol.Message
}

// loopTick runs the clock once. It returns the messages to dispatch.
func (s *Store) loopTick() ([]loopTickResult, error) {
	rows, err := s.loadLoops()
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	now := s.now()
	today := now.UTC().Format(idleCheckDay)
	var due []loopRow
	for _, r := range rows {
		switch {
		case r.every <= 0:
			if err := s.loopRemove(r.node); err != nil {
				return nil, err
			}
		case !r.has:
			// The clock starts when the loop is first seen.
			if err := dbsessions.On(s.db).StartLoop(stmtCtx, dbsessions.StartLoopParams{Node: r.node, StartedAt: now.Unix()}); err != nil {
				return nil, err
			}
		default:
			if r.paused == loopCapped && r.day != today {
				// The cap is a day's cap: a new day lifts it.
				if err := dbsessions.On(s.db).UnpauseLoop(stmtCtx, r.node); err != nil {
					return nil, err
				}
				r.paused = loopRunning
			}
			if r.paused == loopRunning && now.Unix() >= r.next() {
				due = append(due, r)
			}
		}
	}
	if len(due) == 0 {
		return nil, nil
	}
	agents, err := s.Agents(protocol.QueryAgents{})
	if err != nil {
		return nil, err
	}
	graph, err := s.Graph()
	if err != nil {
		return nil, err
	}
	var out []loopTickResult
	for _, r := range due {
		res, err := s.loopOne(r, agents, graph, now, today)
		if err != nil {
			return out, err
		}
		if res.Outcome != "" {
			out = append(out, res)
		}
	}
	return out, nil
}

// loopRemove drops a loop whose setting is gone.
func (s *Store) loopRemove(node string) error {
	return dbsessions.On(s.db).DeleteLoop(stmtCtx, node)
}

func (s *Store) loopLog(node, text string) error {
	s.logf("loop.event", "node", node, "text", text)
	return nil
}

func (s *Store) loopOne(r loopRow, agents []protocol.AgentView, graph protocol.Graph, now time.Time, today string) (loopTickResult, error) {
	res := loopTickResult{Node: r.node}
	skip := func(outcome, why string) (loopTickResult, error) {
		if err := dbsessions.On(s.db).TouchLoop(stmtCtx, dbsessions.TouchLoopParams{LastAt: now.Unix(), Node: r.node}); err != nil {
			return res, err
		}
		text := "Loop " + r.node + ": " + outcome
		if why != "" {
			text += " (" + why + ")"
		}
		res.Outcome = outcome
		return res, s.loopLog(r.node, text)
	}
	var target protocol.AgentView
	var ok bool
	if r.level == "agent" {
		leadSession, err := dborg.New(s.db).AgentLeadSessionLive(stmtCtx, r.node)
		if err != nil && err != sql.ErrNoRows {
			return res, err
		}
		if !leadSession.Valid || strings.TrimSpace(leadSession.String) == "" {
			return skip(protocol.LoopSkippedNone, "no lead session")
		}
		target, ok = agentLoopTarget(agents, strings.TrimSpace(leadSession.String))
		if !ok {
			return skip(protocol.LoopSkippedNone, "no lead session")
		}
	} else {
		target, ok = loopTarget(agents, r.node)
		if !ok {
			return skip(protocol.LoopSkippedNone, "")
		}
	}
	name := firstNonEmpty(target.Profile.Name, target.Title, target.SessionID)
	// Judge the last tick, if it has not been judged yet. A new announce
	// judged it already.
	streak, dayProgress, dayTicks := r.streak, r.dayProgress, r.dayTicks
	if r.day != today {
		// Yesterday's tick is judged below but not counted into today.
		dayProgress, dayTicks = 0, 0
	}
	if r.sessionID != "" && !r.counted {
		open, msgs, err := s.loopMarkers(r.sessionID)
		if err != nil {
			return res, err
		}
		if r.announced || open != r.lastOpen || msgs != r.lastMsgs {
			streak = 0
			if r.day == today {
				dayProgress++
			}
		} else {
			streak++
		}
		if err := dbsessions.On(s.db).JudgeLoopTick(stmtCtx, dbsessions.JudgeLoopTickParams{Streak: int64(streak), DayProgress: int64(dayProgress),
			Day: firstNonEmpty(r.day, today), Node: r.node}); err != nil {
			return res, err
		}
		r.counted = true
	}
	if streak >= protocol.LoopNoProgressStop {
		return s.loopPause(r, res, target, loopNoMoving, fmt.Sprintf("%d ticks in a row with no progress", streak), today)
	}
	// What changed since the last sent tick, from data agent-net already has.
	since := max(r.sentAt, r.startedAt)
	changes, err := s.loopChanges(target.SessionID, since)
	if err != nil {
		return res, err
	}
	if r.mode == protocol.LoopModeOnChange && changes.countsNone() {
		return skip(protocol.LoopSkippedQuiet, "")
	}
	// Pi cannot be woken: its rpc mode does not open an existing session.
	if !target.Online && !wakeHarness(target.Harness) {
		return skip(protocol.LoopSkippedWake, target.Harness)
	}
	if target.Online {
		blocked, err := s.ownerBlocked(target.SessionID)
		if err != nil {
			return res, err
		}
		if target.Status != "idle" || target.Waiting != nil || target.Limited(now) || blocked {
			return skip(protocol.LoopSkippedBusy, "")
		}
	}
	// The cap is the wake rule's, per session, shared with the idle checks.
	woken, err := dbsessions.On(s.db).WakeCount(stmtCtx, target.SessionID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return res, err
	}
	wakeCount := int(woken.WakeDayCount)
	if woken.WakeDay != today {
		wakeCount = 0
	}
	if wakeCount >= wakeDailyCap {
		return s.loopPause(r, res, target, loopCapped, fmt.Sprintf("%d wakes today, the daily cap", wakeCount), today)
	}
	// Send.
	purpose := ""
	for _, n := range graph.Nodes {
		if n.Name == r.node {
			purpose = n.Charter.Purpose
			break
		}
	}
	if purpose == "" {
		// An Agent with no stored purpose gets a prompt without one.
		purpose, _ = dborg.New(s.db).CharterValue(stmtCtx, dborg.CharterValueParams{Level: "agent", Scope: r.node, Attr: "purpose"})
	}
	open, msgs, err := s.loopMarkers(target.SessionID)
	if err != nil {
		return res, err
	}
	outcome := protocol.LoopSent
	if !target.Online {
		outcome = protocol.LoopWoke
	}
	m := protocol.Message{ID: protocol.NewID("m"), ConversationID: protocol.NewID("c"),
		From: "agent-net", FromName: "agent-net", FromHarness: "agent-net", To: target.SessionID,
		Type: protocol.TypeNotification, Body: protocol.LoopMessage(protocol.LoopPrompt{Changes: changes.line(r.sentAt > 0, since), Purpose: purpose, Custom: r.prompt, Plan: r.plan}),
		IdempotencyKey: fmt.Sprintf("loop:%s:%d", target.SessionID, now.Unix()),
		CreatedAt:      now.UTC(), ExpiresAt: now.Add(protocol.DefaultTTL).UTC(), State: protocol.StateStored}
	tx, err := s.db.Begin()
	if err != nil {
		return res, err
	}
	defer tx.Rollback()
	if err = dbmessages.InsertNotification(tx, m); err != nil {
		return res, err
	}
	s.event(tx, "msg.stored", "", m.From, m.ID, "type=notification by=agent-net loop")
	q := dbsessions.On(tx)
	if err = q.CountWake(stmtCtx, dbsessions.CountWakeParams{Day: today, ID: target.SessionID}); err != nil {
		return res, err
	}
	if err = q.MarkLoopSent(stmtCtx, dbsessions.MarkLoopSentParams{LastAt: now.Unix(), SentAt: now.Unix(), SessionID: target.SessionID, Day: today,
		DayTicks: int64(dayTicks + 1), DayProgress: int64(dayProgress), Streak: int64(streak), LastOpen: int64(open), LastMsgs: int64(msgs), Node: r.node}); err != nil {
		return res, err
	}
	if err = tx.Commit(); err != nil {
		return res, err
	}
	s.logf("loop.tick", "node", r.node, "outcome", outcome, "target", name)
	s.logMessage(m)
	res.Outcome, res.Message = outcome, &m
	return res, nil
}

// loopMarkers are the progress markers of the wake rule for one session: its
// open work and the messages it has sent or received from others.
func (s *Store) loopMarkers(session string) (open, msgs int, err error) {
	a, ok, err := s.Agent(session)
	if err != nil {
		return 0, 0, err
	}
	if ok {
		one := []protocol.AgentView{a}
		if err = s.applyPending(one); err != nil {
			return 0, 0, err
		}
		workers, err := s.owningWorkerCount(session)
		if err != nil {
			return 0, 0, err
		}
		open = checkOpenWork(one[0], workers)
	}
	msgs, err = s.checkMessageCount(session)
	return open, msgs, err
}

// loopPause stops the clock and logs the pause.
func (s *Store) loopPause(r loopRow, res loopTickResult, target protocol.AgentView, reason int, why, today string) (loopTickResult, error) {
	ticks, progress := r.dayTicks, r.dayProgress
	if r.day != today {
		ticks, progress = 0, 0
	}
	if err := dbsessions.On(s.db).PauseLoop(stmtCtx, dbsessions.PauseLoopParams{Paused: int64(reason), Day: today,
		DayTicks: int64(ticks), DayProgress: int64(progress), LastAt: s.now().Unix(), Node: r.node}); err != nil {
		return res, err
	}
	res.Outcome = protocol.LoopPaused
	call := ctoOpCallText(protocol.OpLoopResume, map[string]any{"node": r.node, "owner_words": "<quote the owner's words>"})
	return res, s.loopLog(r.node, "Loop "+r.node+": "+protocol.LoopPaused+" ("+why+"). The CTO resumes it with "+call)
}

// loopAnnounce attaches the next announce after a tick to the loop log as
// its result line. It runs for every announce and costs one small read.
func (s *Store) loopAnnounce(session, task string) error {
	s.checkMu.Lock()
	defer s.checkMu.Unlock()
	q := dbsessions.On(s.db)
	loop, err := q.AwaitingLoop(stmtCtx, session)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	line := askFirstLine(task, 160)
	node, day, counted, progress, streak := loop.Node, loop.Day, loop.Counted, loop.DayProgress, loop.Streak
	if counted == 0 {
		counted = 1
		streak = 0
		if day == s.now().UTC().Format(idleCheckDay) {
			progress++
		}
	}
	if err := q.RecordLoopResult(stmtCtx, dbsessions.RecordLoopResultParams{Counted: counted, DayProgress: progress, Streak: streak, LastResult: line, Node: node}); err != nil {
		return err
	}
	if line == "" {
		return nil
	}
	return s.loopLog(node, "Loop "+node+" result: "+line)
}

// ResumeLoopOnOwnerWords restarts a paused loop on the owner's quoted chat
// words (decision 0196). It needs no stored ask and clears the streak and the
// clock so the next tick starts fresh.
func (s *Store) ResumeLoopOnOwnerWords(frame protocol.LoopResumeFrame) (protocol.LoopResumeResult, error) {
	node := strings.TrimSpace(frame.Node)
	if node == "" {
		return protocol.LoopResumeResult{}, reject("loop_resume needs the loop id")
	}
	words := strings.TrimSpace(frame.OwnerWords)
	if words == "" {
		return protocol.LoopResumeResult{}, reject("owner_words is required: quote what the owner typed")
	}
	if !frame.WordsVerified {
		return protocol.LoopResumeResult{}, reject("owner_words were not verified: the owner must have typed them")
	}
	q := dbsessions.On(s.db)
	paused, err := q.LoopPaused(stmtCtx, node)
	if errors.Is(err, sql.ErrNoRows) {
		return protocol.LoopResumeResult{}, reject("unknown loop %q", node)
	}
	if err != nil {
		return protocol.LoopResumeResult{}, err
	}
	if paused == loopRunning {
		return protocol.LoopResumeResult{}, reject("loop %q is not paused", node)
	}
	s.checkMu.Lock()
	err = q.ResumeLoop(stmtCtx, node)
	s.checkMu.Unlock()
	if err != nil {
		return protocol.LoopResumeResult{}, err
	}
	by := "the owner"
	if frame.By == "cto" {
		by = "the CTO on the owner's words"
	}
	if err := s.loopLog(node, "Loop "+node+": resume by "+by); err != nil {
		return protocol.LoopResumeResult{}, err
	}
	return protocol.LoopResumeResult{Node: node, Status: "resumed"}, nil
}

// loopTick runs the standing loops' clock and dispatches what it stored. A
// message to an offline session goes through the wake path, which resumes the
// same session and never starts a new one.
func (g *Gateway) loopTick(ctx context.Context) {
	results, err := g.store.loopTick()
	if err != nil {
		g.logLine("error", "where", "standing loops", "err", err)
	}
	for _, r := range results {
		if r.Message != nil {
			g.dispatch(ctx, *r.Message)
		}
	}
}

// loopChanges is what happened to one session since a time: messages to it,
// worker hand-backs to it and step tasks for it. Each is a list of ids. It is
// three small queries, run only for a due tick. The start is inclusive, so a
// change in the same second as the last tick is reported twice rather than missed.
type loopChanges struct {
	messages, handbacks, steps []string
}

// countsNone is true when none of the id lists has an entry.
func (c loopChanges) countsNone() bool {
	return len(c.messages)+len(c.handbacks)+len(c.steps) == 0
}

const loopChangeIDs = 5

func (s *Store) loopChanges(session string, sinceUnix int64) (loopChanges, error) {
	var c loopChanges
	nano := sinceUnix * int64(time.Second)
	var err error
	if c.messages, err = dbmessages.LoopMessageIDs(s.db, session, nano); err != nil {
		return c, err
	}
	if c.steps, err = dbmessages.LoopStepIDs(s.db, session, nano); err != nil {
		return c, err
	}
	if c.handbacks, err = dbworkers.New(s.db).CallerHandbackSessions(stmtCtx, dbworkers.CallerHandbackSessionsParams{EndedAt: sinceUnix, CallerSessionID: session}); err != nil {
		return c, err
	}
	return c, nil
}

// line is the prompt's opening: what changed, with counts and ids.
func (c loopChanges) line(afterTick bool, sinceUnix int64) string {
	at := time.Unix(sinceUnix, 0).UTC().Format("15:04") + " UTC"
	if c.countsNone() {
		return "Nothing new since " + at
	}
	label := "Since the loop started (" + at + ")"
	if afterTick {
		label = "Since your last loop tick (" + at + ")"
	}
	part := func(ids []string, one, many string) string {
		if len(ids) == 0 {
			return ""
		}
		shown, more := ids, ""
		if len(shown) > loopChangeIDs {
			shown, more = shown[:loopChangeIDs], fmt.Sprintf(", +%d more", len(ids)-loopChangeIDs)
		}
		noun := many
		if len(ids) == 1 {
			noun = one
		}
		return fmt.Sprintf("%d %s (%s%s)", len(ids), noun, strings.Join(shown, ", "), more)
	}
	var parts []string
	for _, p := range []string{
		part(c.messages, "message", "messages"),
		part(c.handbacks, "worker hand-back", "worker hand-backs"),
		part(c.steps, "step task", "step tasks"),
	} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return label + ": " + strings.Join(parts, ", ")
}
