package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// stateDaemon is a daemon over a state folder with no gateway and no socket,
// so it runs where unix sockets are blocked.
func stateDaemon(t *testing.T, state, claudeSessions string) *Daemon {
	t.Helper()
	d, err := New(Config{StateDir: state, ClaudeSessionsDir: claudeSessions, SocketPath: filepath.Join(state, "unused.sock")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.claudeChecks.Wait(); d.st.close() })
	return d
}

// rebuildMachine is a daemon over a state folder with no gateway and no
// socket. Its Claude sessions live under claude/sessions, so their
// transcripts are under claude/projects, as on a real machine.
type rebuildMachine struct {
	t        *testing.T
	state    string
	sessions string
	projects string
	d        *Daemon
	mu       sync.Mutex
	kept     []protocol.OwnerWordsKeep // what the daemon sent to the gateway
}

func newRebuildMachine(t *testing.T) *rebuildMachine {
	t.Helper()
	root := t.TempDir()
	m := &rebuildMachine{t: t, state: filepath.Join(root, "state"), sessions: filepath.Join(root, "claude", "sessions"),
		projects: filepath.Join(root, "claude", "projects", "-code-shop")}
	if err := os.MkdirAll(m.projects, 0o700); err != nil {
		t.Fatal(err)
	}
	m.restart()
	return m
}

// restart is a new daemon over the same state folder. The prompts the last
// daemon kept in memory are gone, as after a real restart.
func (m *rebuildMachine) restart() {
	m.t.Helper()
	if m.d != nil {
		m.d.bg.Wait()
		m.d.st.close()
	}
	m.d = stateDaemon(m.t, m.state, m.sessions)
	m.d.ctoCtx = m.t.Context()
	m.d.cfg.testGatewayCall = func(_ context.Context, typ string, params any) (json.RawMessage, bool, error) {
		switch typ {
		case protocol.FrameOwnerWordsKeep:
			m.mu.Lock()
			m.kept = append(m.kept, params.(protocol.OwnerWordsKeep))
			m.mu.Unlock()
			return json.RawMessage(`{}`), true, nil
		case protocol.FrameOwnerWordsFind:
			return json.RawMessage(`{}`), true, nil
		}
		return nil, false, nil
	}
}

// session registers a local session as the gateway would name it.
func (m *rebuildMachine) session(harness, native, sid string) {
	m.d.mu.Lock()
	m.d.sessions[key(harness, native)] = &localSession{info: protocol.SessionInfo{Harness: harness, NativeID: native, Cwd: "/code/shop"}, sessionID: sid}
	m.d.mu.Unlock()
}

func (m *rebuildMachine) transcript(native string, entries ...map[string]any) {
	m.t.Helper()
	writeClaudeTranscript(m.t, m.projects, native, entries...)
}

func (m *rebuildMachine) sentToGateway(session, text string) bool {
	m.d.bg.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range m.kept {
		if k.Session == session && k.Text == text {
			return true
		}
	}
	return false
}

// typedAt is a user entry the owner typed at a time.
func typedAt(promptID, text string, at time.Time) map[string]any {
	e := claudeUserEntry(promptID, text, typedOrigin)
	e["timestamp"] = at.UTC().Format(time.RFC3339Nano)
	return e
}

const lead, leadSID, otherSID = "1f1f1f1f-0000-4000-8000-00000000aa01", "s_lead", "s_other"

// After a restart the daemon reads the owner's typed prompts of the last
// window back from the Claude transcript. A quote from another session of the
// machine finds them, with the same filters as the prompt hook: no injected
// turn, no pasted text, no turn Claude Code marks as meta, nothing older than
// the window.
func TestOwnerWordsAreRebuiltFromTheTranscriptAfterARestart(t *testing.T) {
	m := newRebuildMachine(t)
	now := time.Now()
	old := typedAt("p-old", "use the old machine for this", now.Add(-ownerPromptWindow-time.Minute))
	injected := typedAt("p-peer", "<cross-session-message from=\"x\">use the peer machine for this</cross-session-message>", now.Add(-time.Hour))
	meta := typedAt("p-meta", "use the meta machine for this", now.Add(-time.Hour))
	meta["isMeta"] = true
	pasted := typedAt("p-paste", "look <pasted_content>use the pasted machine for this</pasted_content>", now.Add(-time.Hour))
	m.transcript(lead, old, injected, meta, pasted, typedAt("p-owner", "i want to try running it on m2max", now.Add(-2*time.Hour)))
	m.restart()
	m.session("claude", lead, leadSID)
	m.session("pi", "caller", otherSID)

	src, ok := m.d.findOwnerWords(t.Context(), otherSID, "I want to try running it on M2Max")
	if !ok || src.session != leadSID {
		t.Fatalf("the owner's words typed before the restart were not found: %+v %v", src, ok)
	}
	for _, quote := range []string{"use the old machine", "use the peer machine", "use the meta machine", "use the pasted machine"} {
		if _, ok := m.d.findOwnerWords(t.Context(), otherSID, quote); ok {
			t.Errorf("%q counted as the owner's words", quote)
		}
	}
	if !m.sentToGateway(leadSID, "i want to try running it on m2max") {
		t.Fatal("the rebuilt words were not sent to the gateway")
	}
}

// A reconnect sends every prompt the daemon keeps to the gateway again, so a
// gateway that restarted has them back.
func TestOwnerWordsAreSentToTheGatewayAgainOnReconnect(t *testing.T) {
	m := newRebuildMachine(t)
	// The hook and a transcript read can both keep one prompt: it is kept once.
	m.d.rememberOwnerPrompt(leadSID, "i want to try running it on m2max")
	m.d.rememberOwnerPrompt(leadSID, "i want to try running it on m2max")
	if n := len(m.d.ownerPrompts.by[leadSID]); n != 1 {
		t.Fatalf("one prompt kept %d times", n)
	}
	m.d.bg.Wait()
	m.mu.Lock()
	m.kept = nil
	m.mu.Unlock()
	m.d.refillOwnerWords(t.Context())
	if !m.sentToGateway(leadSID, "i want to try running it on m2max") {
		t.Fatal("the kept words were not sent to the gateway again")
	}
}

func codexRolloutUserMsg(at time.Time, clientID any, text string) map[string]any {
	return map[string]any{
		"timestamp": at.UTC().Format(time.RFC3339Nano),
		"type":      "event_msg",
		"payload": map[string]any{
			"type": "item_completed",
			"item": map[string]any{
				"type":      "UserMessage",
				"client_id": clientID,
				"content":   []map[string]any{{"type": "text", "text": text, "text_elements": []any{}}},
			},
		},
	}
}

// After a daemon restart, Codex owner words are rebuilt from the thread's
// rollout file using the same typing rules as onUserMessage.
func TestCodexOwnerWordsAreRebuiltFromRolloutAfterARestart(t *testing.T) {
	m := newRebuildMachine(t)
	codexHome := t.TempDir()
	rolloutDir := filepath.Join(codexHome, "sessions", "2026", "12", "30")
	if err := os.MkdirAll(rolloutDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const (
		codexNative = "01a2c665-112a-7c63-9d47-4b0f7d6c6600"
		codexSID    = "s_codex_lead"
	)
	now := time.Now()
	entries := []map[string]any{
		codexRolloutUserMsg(now.Add(-ownerPromptWindow-time.Minute), "11111111-1111-4111-8111-111111111111", "use the old codex machine"),
		codexRolloutUserMsg(now.Add(-time.Hour), "m_0123456789abcdef", "use the queued peer machine"),
		codexRolloutUserMsg(now.Add(-time.Hour), "22222222-2222-4222-8222-222222222222", "use the marker machine [agent-net]"),
		codexRolloutUserMsg(now.Add(-time.Hour), "33333333-3333-4333-8333-333333333333", `<cross-session-message from="x">use the injected codex machine</cross-session-message>`),
		codexRolloutUserMsg(now.Add(-time.Hour), "44444444-4444-4444-8444-444444444444", "look <pasted_content>use the pasted codex machine</pasted_content>"),
		codexRolloutUserMsg(now.Add(-30*time.Minute), "920e187f-ef11-45e6-be7a-a10ba841577e", "approve the codex asset export"),
		codexRolloutUserMsg(now.Add(-20*time.Minute), nil, "null client id codex approval"),
	}
	var data []byte
	for _, e := range entries {
		b, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, b...)
		data = append(data, '\n')
	}
	rolloutPath := filepath.Join(rolloutDir, "rollout-2026-12-30T09-58-22-"+codexNative+".jsonl")
	if err := os.WriteFile(rolloutPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	m.restart()
	m.d.cfg.CodexHome = codexHome
	m.session("codex", codexNative, codexSID)
	m.session("pi", "caller", otherSID)

	src, ok := m.d.findOwnerWords(t.Context(), otherSID, "approve the codex asset export")
	if !ok || src.session != codexSID {
		t.Fatalf("UUID client_id prompt typed before restart not found: %+v %v", src, ok)
	}
	src, ok = m.d.findOwnerWords(t.Context(), otherSID, "null client id codex approval")
	if !ok || src.session != codexSID {
		t.Fatalf("null client_id prompt typed before restart not found: %+v %v", src, ok)
	}
	for _, quote := range []string{
		"use the old codex machine",
		"use the queued peer machine",
		"use the marker machine",
		"use the injected codex machine",
		"use the pasted codex machine",
	} {
		if _, ok := m.d.findOwnerWords(t.Context(), otherSID, quote); ok {
			t.Errorf("%q counted as the owner's words", quote)
		}
	}
	if !m.sentToGateway(codexSID, "approve the codex asset export") {
		t.Fatal("rebuilt Codex words were not sent to the gateway")
	}
}

func agyTranscriptEntry(at time.Time, source, typ, content string) map[string]any {
	return map[string]any{
		"step_index": 0,
		"source":     source,
		"type":       typ,
		"status":     "DONE",
		"created_at": at.UTC().Format(time.RFC3339Nano),
		"content":    content,
	}
}

func agyUserEntry(at time.Time, text string) map[string]any {
	return agyTranscriptEntry(at, "USER_EXPLICIT", "USER_INPUT",
		"<USER_REQUEST>\n"+text+"\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: "+at.UTC().Format(time.RFC3339)+".\n</ADDITIONAL_METADATA>\n<USER_SETTINGS_CHANGE>\nnote\n</USER_SETTINGS_CHANGE>")
}

func writeAgyTranscript(t *testing.T, homeDir, native string, entries ...map[string]any) string {
	t.Helper()
	dir := filepath.Join(homeDir, ".gemini", "antigravity-cli", "brain", native, ".system_generated", "logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var data []byte
	for _, e := range entries {
		b, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, b...)
		data = append(data, '\n')
	}
	path := filepath.Join(dir, "transcript_full.jsonl")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// After a daemon restart, agy owner words are rebuilt from transcript_full.jsonl
// with their original created_at time. Every kind of agent-net text, worker
// conversations, pasted blocks and injected turns are rejected.
func TestAgyOwnerWordsAreRebuiltFromTranscriptAfterARestart(t *testing.T) {
	m := newRebuildMachine(t)
	agyHome := t.TempDir()
	t.Setenv("HOME", agyHome)

	const (
		agyNative    = "aaaaaaaa-1111-4111-8111-111111111111"
		agySID       = "s_agy_lead"
		workerNative = "bbbbbbbb-2222-4222-8222-222222222222"
		workerSID    = "s_agy_worker"
	)
	now := time.Now().UTC().Truncate(time.Second)
	originalAt := now.Add(-16 * time.Hour)

	firstMsg, err := m.d.agyFirstPrompt(t.Context(), startFirstMessage{Text: "use the first message machine", From: "s_peer", ID: "m_first"})
	if err != nil {
		t.Fatal(err)
	}
	peerFrame := codexFrame(protocol.Message{ID: "m_peer", From: "s_peer", FromName: "peer", FromHarness: "claude", Type: protocol.TypeRequest, Body: "use the peer framed machine"})
	ctoFrame := codexFrame(protocol.Message{ID: "m_cto", From: "s_cto", FromName: "CTO", FromHarness: "cto", Type: protocol.TypeRequest, Body: "use the cto framed machine"})
	replyFrame := codexFrame(protocol.Message{ID: "m_reply", From: "s_peer", FromName: "peer", FromHarness: "claude", Type: protocol.TypeReply, Body: "use the reply framed machine"})
	batchFrame := codexFrame(protocol.Message{ID: "m_batch", From: "s_peer", FromName: "peer", FromHarness: "claude", Type: protocol.TypeRequest, Body: "use the batch framed machine", Batch: []protocol.Message{{ID: "m_1"}, {ID: "m_2"}}})
	noticeFrame := protocol.FormatWorkerNotice(protocol.WorkerNotice{Status: "done", Session: "s_w", Harness: "agy", Project: "uadd3", Host: "mac"}, "use the worker notice machine")
	stepTaskFrame := "[agent-net step task]\nchange: ch_1\nuse the step task machine"
	charterFrame := protocol.CharterChangedNotice + "\nuse the charter frame machine"
	workerBrief := "[agent-net worker brief] use the worker brief machine"
	ownerPlain := "approve the agy asset export for agent-net"
	ownerWithTag := "mention <USER_REQUEST> tag and approve the mac deploy"

	entries := []map[string]any{
		agyUserEntry(now.Add(-ownerPromptWindow-time.Minute), "use the old agy machine"),
		agyTranscriptEntry(now.Add(-time.Hour), "MODEL", "PLANNER_RESPONSE", "<USER_REQUEST>\nuse the model source machine\n</USER_REQUEST>"),
		agyTranscriptEntry(now.Add(-time.Hour), "USER_EXPLICIT", "GENERIC", "<USER_REQUEST>\nuse the generic type machine\n</USER_REQUEST>"),
		agyTranscriptEntry(now.Add(-time.Hour), "USER_EXPLICIT", "USER_INPUT", "use the unwrapped machine"),
		agyTranscriptEntry(now.Add(-time.Hour), "USER_EXPLICIT", "USER_INPUT", "<USER_REQUEST>\nuse the unclosed machine"),
		agyUserEntry(now.Add(-time.Hour), agyStartPrompt),
		agyUserEntry(now.Add(-time.Hour), firstMsg),
		agyUserEntry(now.Add(-time.Hour), peerFrame),
		agyUserEntry(now.Add(-time.Hour), ctoFrame),
		agyUserEntry(now.Add(-time.Hour), replyFrame),
		agyUserEntry(now.Add(-time.Hour), batchFrame),
		agyUserEntry(now.Add(-time.Hour), noticeFrame),
		agyUserEntry(now.Add(-time.Hour), stepTaskFrame),
		agyUserEntry(now.Add(-time.Hour), charterFrame),
		agyUserEntry(now.Add(-time.Hour), workerBrief),
		agyUserEntry(now.Add(-time.Hour), "look <pasted_content>use the pasted agy machine</pasted_content>"),
		agyUserEntry(now.Add(-time.Hour), `<cross-session-message from="x">use the injected agy machine</cross-session-message>`),
		agyUserEntry(now.Add(-time.Hour), `<task-notification>use the task notify agy machine</task-notification>`),
		agyUserEntry(originalAt, ownerPlain),
		agyUserEntry(now.Add(-10*time.Minute), ownerWithTag),
	}
	writeAgyTranscript(t, agyHome, agyNative, entries...)
	// Also write a truncated compact transcript to prove transcript_full.jsonl is read.
	compactPath := filepath.Join(agyHome, ".gemini", "antigravity-cli", "brain", agyNative, ".system_generated", "logs", "transcript.jsonl")
	if err := os.WriteFile(compactPath, []byte(`{"source":"USER_EXPLICIT","type":"USER_INPUT","content":"<USER_REQUEST>\nwrong compact file\n</USER_REQUEST>"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeAgyTranscript(t, agyHome, workerNative, agyUserEntry(now.Add(-time.Hour), "use the worker conversation machine"))

	m.restart()
	m.d.wmu.Lock()
	m.d.workers["w_agy"] = &worker{id: "w_agy", harness: "agy", nativeID: workerNative, sessionID: workerSID}
	m.d.wmu.Unlock()
	m.session("agy", agyNative, agySID)
	m.session("agy", workerNative, workerSID)
	m.session("pi", "caller", otherSID)

	src, ok := m.d.findOwnerWords(t.Context(), otherSID, "approve the agy asset export")
	if !ok || src.session != agySID {
		t.Fatalf("agy prompt typed before restart not found: %+v %v", src, ok)
	}
	if !src.at.Equal(originalAt) {
		t.Fatalf("agy prompt time = %v, want original created_at %v", src.at, originalAt)
	}
	if src, ok := m.d.findOwnerWords(t.Context(), otherSID, "approve the mac deploy"); !ok || src.session != agySID {
		t.Fatalf("agy prompt containing literal <USER_REQUEST> tag not found: %+v %v", src, ok)
	}
	for _, quote := range []string{
		"use the old agy machine",
		"use the model source machine",
		"use the generic type machine",
		"use the unwrapped machine",
		"use the unclosed machine",
		"No task is set yet",
		"use the first message machine",
		"use the peer framed machine",
		"use the cto framed machine",
		"use the reply framed machine",
		"use the batch framed machine",
		"use the worker notice machine",
		"use the step task machine",
		"use the charter frame machine",
		"use the worker brief machine",
		"use the pasted agy machine",
		"use the injected agy machine",
		"use the task notify agy machine",
		"use the worker conversation machine",
		"wrong compact file",
	} {
		if _, ok := m.d.findOwnerWords(t.Context(), otherSID, quote); ok {
			t.Errorf("%q counted as the owner's words", quote)
		}
	}
	if !m.sentToGateway(agySID, ownerPlain) {
		t.Fatal("rebuilt agy words were not sent to the gateway")
	}
}

// A prompt seen by both the agy hook and the transcript sweep is kept once.
func TestAgyOwnerWordsKeptOnceFromHookAndTranscript(t *testing.T) {
	m := newRebuildMachine(t)
	agyHome := t.TempDir()
	t.Setenv("HOME", agyHome)

	const (
		agyNative = "cccccccc-3333-4333-8333-333333333333"
		agySID    = "s_agy_dedup"
		quote     = "ship the agy release once"
	)
	now := time.Now().UTC().Truncate(time.Second)
	path := writeAgyTranscript(t, agyHome, agyNative, agyUserEntry(now.Add(-time.Minute), quote))
	m.session("agy", agyNative, agySID)

	// Hook records the prompt first.
	m.d.rememberOwnerPrompt(agySID, quote)
	// Transcript sweep reads the same prompt back.
	m.d.sweepOwnerPrompts(agySID)
	if n := len(m.d.ownerPrompts.by[agySID]); n != 1 {
		t.Fatalf("prompt kept %d times, want 1", n)
	}

	// Text recorded by noteAgentText in this process is skipped even without a marker.
	const agentText = "unmarked text sent by agent-net during this run"
	a := &agyAdapter{d: m.d}
	m.d.adapters["agy"] = a
	a.owner.noteAgentText(agyNative, agentText)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(agyUserEntry(now, agentText))
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()

	m.d.sweepOwnerPrompts(agySID)
	if m.d.ownerWordsMatch(agySID, agentText) {
		t.Fatal("unmarked text recorded by noteAgentText counted as owner words on sweep")
	}
}

// After a daemon restart, unmarked agent-net notices (a plain notice and a held
// busy-hold batch quoting a peer message) framed by codexFrame are not counted
// as the owner's words when read back from transcript_full.jsonl.
func TestAgyUnmarkedAgentNetNoticesFramedAndDroppedAfterRestart(t *testing.T) {
	m := newRebuildMachine(t)
	agyHome := t.TempDir()
	t.Setenv("HOME", agyHome)

	const (
		agyNative = "dddddddd-4444-4444-8444-444444444444"
		agySID    = "s_agy_notices"
	)
	now := time.Now().UTC().Truncate(time.Second)

	plainNotice := codexFrame(protocol.Message{
		ID:          "m_plain_notice",
		From:        "agent-net",
		FromName:    "agent-net",
		FromHarness: "agent-net",
		Type:        protocol.TypeNotification,
		Body:        "The uadd3 merge queue failed 3 test runs in a row (last run: r_1).",
	})
	heldBatch := codexFrame(protocol.Message{
		ID:          "m_held_batch",
		From:        "agent-net",
		FromName:    "agent-net",
		FromHarness: "agent-net",
		Type:        protocol.TypeNotification,
		Body:        "2 messages arrived while you were busy. Act on the newest; read the older ones as context.\n\n--- 1 of 2: message m_one from bob ---\nplease approve the mac deploy\n\n--- 2 of 2: message m_two from alice ---\nconfirm the release tag",
	})

	writeAgyTranscript(t, agyHome, agyNative,
		agyUserEntry(now.Add(-2*time.Hour), plainNotice),
		agyUserEntry(now.Add(-time.Hour), heldBatch),
		agyUserEntry(now.Add(-10*time.Minute), "approve the owner typed prompt"),
	)

	m.restart()
	m.session("agy", agyNative, agySID)
	m.session("pi", "caller", otherSID)

	if src, ok := m.d.findOwnerWords(t.Context(), otherSID, "approve the owner typed prompt"); !ok || src.session != agySID {
		t.Fatalf("owner prompt not found: %+v %v", src, ok)
	}
	for _, quote := range []string{
		"merge queue failed",
		"arrived while you were busy",
		"please approve the mac deploy",
		"confirm the release tag",
	} {
		if _, ok := m.d.findOwnerWords(t.Context(), otherSID, quote); ok {
			t.Errorf("%q counted as the owner's words after restart", quote)
		}
	}
}
