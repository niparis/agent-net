package daemon

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"path/filepath"
	"strings"
	"time"
)

// Owner words in Codex come from two places:
//   - item/started userMessage notifications in codexAdapter.onUserMessage
//     (when the adapter receives notifications for a subscribed thread);
//   - the thread's rollout JSONL file, read back by sweepCodexOwnerPrompts
//     after a daemon restart and on unsubscribed terminal threads (codex
//     app-server only emits item/started to clients subscribed to the thread).
//
// In both places, a prompt entered in the real Codex terminal carries a UUID
// clientId/client_id (or none when a client omits it), while messages
// agent-net queues or steers carry its own message ID (m_...).

var codexUserMessageMark = []byte(`"UserMessage"`)

// isAgentNetCodexMessageID reports whether clientID is an agent-net message ID
// passed as clientUserMessageId on thread/queue/add or turn/steer.
func isAgentNetCodexMessageID(id string) bool {
	return strings.HasPrefix(id, "m_")
}

// codexNativeOf names the Codex thread behind a network session, or "" when it
// is not a Codex session of this daemon.
func (d *Daemon) codexNativeOf(session string) string {
	if session == "" {
		return ""
	}
	if ls := d.sessionByID(session); ls != nil {
		if info := d.infoOf(ls); info.Harness == "codex" {
			return info.NativeID
		}
	}
	return ""
}

// codexRolloutPath returns the rollout JSONL file for a Codex thread, preferring
// the path reported by thread/read and falling back to scanning CodexHome.
func (d *Daemon) codexRolloutPath(native string) string {
	if native == "" || strings.ContainsAny(native, `/\`) {
		return ""
	}
	if a := d.codexAdapter(); a != nil {
		if th, ok := a.thread(native); ok && th.Path != "" {
			return th.Path
		}
	}
	if d.cfg.CodexHome == "" {
		return ""
	}
	root := filepath.Join(d.cfg.CodexHome, "sessions")
	var found string
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if strings.HasPrefix(name, "rollout-") && strings.HasSuffix(name, ".jsonl") && strings.Contains(name, native) {
			found = path
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// codexRolloutUserMessage parses one rollout event_msg line and returns the
// owner's typed text and time when the line is a human UserMessage that was
// not sent by agent-net.
func codexRolloutUserMessage(line []byte) (string, time.Time, bool) {
	if !bytes.Contains(line, codexUserMessageMark) {
		return "", time.Time{}, false
	}
	var e struct {
		Type      string `json:"type"`
		Timestamp string `json:"timestamp"`
		Payload   struct {
			Type string `json:"type"`
			Item struct {
				Type     string `json:"type"`
				ClientID string `json:"client_id"`
				Content  []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"item"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &e) != nil || e.Type != "event_msg" || e.Payload.Type != "item_completed" || e.Payload.Item.Type != "UserMessage" {
		return "", time.Time{}, false
	}
	if isAgentNetCodexMessageID(e.Payload.Item.ClientID) {
		return "", time.Time{}, false
	}
	var b strings.Builder
	for _, c := range e.Payload.Item.Content {
		if c.Type == "" || c.Type == "text" {
			b.WriteString(c.Text)
		}
	}
	text := b.String()
	if strings.TrimSpace(text) == "" || strings.Contains(text, "[agent-net]") || !isHumanClaudePrompt(text) {
		return "", time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, e.Timestamp)
	if err != nil {
		return "", time.Time{}, false
	}
	return text, at, true
}

// sweepCodexOwnerPrompts reads new typed UserMessage items from a Codex
// session's rollout file into memory and sends them to the gateway. It uses
// the same typing rules as codexAdapter.onUserMessage and never writes owner
// words to disk.
func (d *Daemon) sweepCodexOwnerPrompts(session string) {
	native := d.codexNativeOf(session)
	if native == "" || d.workerBySession(session) != nil {
		return
	}
	path := d.codexRolloutPath(native)
	if path == "" {
		return
	}
	now := d.ownerPromptNow()
	type foundPrompt struct {
		text string
		at   time.Time
	}
	var found []foundPrompt
	d.ownerPrompts.sweepMu.Lock()
	off, primed := d.ownerPrompts.scanned[path]
	end, err := readTranscriptFrom(path, off, primed, now.Add(-ownerPromptWindow), func(line []byte) {
		if text, at, ok := codexRolloutUserMessage(line); ok && now.Sub(at) <= ownerPromptWindow {
			found = append(found, foundPrompt{text: text, at: at})
		}
	})
	if err != nil {
		d.ownerPrompts.sweepMu.Unlock()
		return
	}
	if d.ownerPrompts.scanned == nil {
		d.ownerPrompts.scanned = map[string]int64{}
	}
	d.ownerPrompts.scanned[path] = end
	d.ownerPrompts.sweepMu.Unlock()
	for _, p := range found {
		d.rememberOwnerPromptAt(session, p.text, p.at)
	}
}
