package daemon

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/niparis/agent-net/internal/claudetext"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/redact"
)

type claudeCTOHarness struct{}

func (claudeCTOHarness) name() string { return "claude" }

// The CTO's Claude job runs on the shared role engine in role_session.go
// (decision 0203, part 2C.6), as ctoClaudeJob. What stays here is the CTO's
// own use of it: the conversation it sends to, frames, and the transcript the
// owner's timeline reads.

// IsClaudeCTOJob says whether job is the Claude background job bound as the
// CTO's conversation. The Claude adapter compacts that job at the cto agent
// level, and the owner's open attach client does not stop it.
func (d *Daemon) IsClaudeCTOJob(job string) bool {
	return d.ctoClaudeJob().isJob(job)
}

// releaseClaudeCTOLocked forgets the CTO's Claude job without ending it. The
// caller holds cto.mu.
func (d *Daemon) releaseClaudeCTOLocked() {
	d.ctoClaudeJob().releaseLocked()
}

// detachClaudeCTOLocked forgets the CTO's Claude job under cto.mu and returns
// the rest of its stop, which runs after cto.mu is released (B12).
func (d *Daemon) detachClaudeCTOLocked(reason string) ctoStop {
	return d.detachRoleClaudeLocked(d.ctoClaudeJob(), reason)
}

// adoptLiveClaudeCTO restores the process root before reconnecting MCP children.
func (d *Daemon) adoptLiveClaudeCTO() bool {
	return d.adoptRoleClaude(d.ctoClaudeJob(), func() (string, bool) {
		models, _, err := d.localCTOModelSettings()
		return models.Claude, err == nil
	})
}

const claudeCTORestartNotice = "The CTO's Claude conversation was closed by Claude Code; started a new one."

// withoutEnvKey returns env without any entry for key.
func withoutEnvKey(env []string, key string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); k != key {
			out = append(out, kv)
		}
	}
	return out
}

func claudeTrustPrompt(output []byte) bool {
	text := strings.ToLower(string(output))
	return strings.Contains(text, "trust") && (strings.Contains(text, "workspace") || strings.Contains(text, "project") || strings.Contains(text, "folder"))
}

func claudeCTOErrorOutput(output []byte) string {
	lines := strings.Split(string(output), "\n")
	if len(lines) > 2 {
		lines = lines[:2]
	}
	for i, line := range lines {
		lines[i] = redact.Args(strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return ' '
			}
			return r
		}, line)))
	}
	return redact.Cut(redact.Secrets(strings.TrimSpace(strings.Join(lines, " · "))), 500)
}

// ctoFrameNamePattern keeps a frame attribute to letters, digits, "_", "." and
// "-", so a value cannot close the frame it is written into.
var ctoFrameNamePattern = regexp.MustCompile(`[^A-Za-z0-9_.-]`)

// CTOFirstPrompt is the text of one message to the Claude CTO. The owner's
// frame is used only when label is empty; every other sender gets agent-net's
// labelled frame. The inbox delivery writes it as a frame, and a restart for
// delivery gives it as the first prompt, so every copy of a message names the
// same sender and carries msgID.
func CTOFirstPrompt(msgID, label, text string) string {
	id := ctoFrameNamePattern.ReplaceAllString(msgID, "-")
	if label == "" {
		return fmt.Sprintf("<cross-session-message from-name=\"owner\" from-mode=\"prompting\" msg-id=\"%s\">\n%s\n\n[agent-net] This is the owner speaking. Please answer in this conversation.\n</cross-session-message>", id, CTOFrameText(text))
	}
	return fmt.Sprintf("<cross-session-message from-name=\"agent-net\" from-mode=\"prompting\" msg-id=\"%s\">\n[agent-net: %s]\n\n%s\n</cross-session-message>", id, CTOFrameText(label), CTOFrameText(text))
}

// CTOFrameText stops text from closing or opening a cross-session frame. The
// Claude adapter uses it for every frame, so a body cannot fake the wrapper.
func CTOFrameText(text string) string {
	text = protocol.NeutralizeMarkers(text)
	text = strings.ReplaceAll(text, "</cross-session-message", "</​cross-session-message")
	return strings.ReplaceAll(text, "<cross-session-message", "<​cross-session-message")
}

func (claudeCTOHarness) send(ctx context.Context, d *Daemon, text string) (any, error) {
	return d.claudeCTOSend(ctx, text, "")
}

func (claudeCTOHarness) sendSystem(ctx context.Context, d *Daemon, label, text string) (any, error) {
	return d.claudeCTOSend(ctx, text, label)
}

// claudeCTOSend delivers text to the CTO's Claude conversation. An empty label
// is the owner's words; a label marks agent-net's own prompt.
func (d *Daemon) claudeCTOSend(ctx context.Context, text, label string) (any, error) {
	settings, err := d.ctoSettings(ctx, protocol.CTOSettingsRequest{})
	if err != nil {
		return nil, err
	}
	model := settings.ClaudeModel
	id, err := d.claudeCTOSession()
	if err != nil {
		return nil, err
	}
	if err = d.startRoleClaude(ctx, d.ctoClaudeJob(), id, model, ""); err != nil {
		return nil, err
	}
	d.cto.mu.Lock()
	oldID := id
	id = d.claudeCTO.sessionID()
	d.cto.mu.Unlock()
	if err = d.saveClaudeCTOSession(oldID, id); err != nil {
		return nil, err
	}
	a, err := d.claudeCTODeliverer()
	if err != nil {
		return nil, err
	}
	msgID, _ := ctx.Value(ctoMessageIDKey{}).(string)
	if msgID == "" {
		msgID = protocol.NewToken()
	}
	watch := &ctoTranscriptWatch{projects: filepath.Join(filepath.Dir(d.cfg.ClaudeSessionsDir), "projects"), session: id, needle: []byte(msgID)}
	watch.start()
	deadline, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		var res Result
		if label == "" {
			res = a.DeliverCTO(deadline, protocol.SessionInfo{Harness: "claude", NativeID: id}, msgID, text)
		} else {
			res = a.DeliverCTOSystem(deadline, protocol.SessionInfo{Harness: "claude", NativeID: id}, msgID, label, text)
		}
		if res.Delivered {
			d.confirmClaudeCTODelivery(watch, msgID, label, text)
			return map[string]string{"session_id": id}, nil
		}
		select {
		case <-deadline.Done():
			return nil, fmt.Errorf("send to CTO Claude: %s", res.Detail)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// saveClaudeCTOSession stores the conversation the CTO's Claude runs now,
// which a resume can change from oldID, and moves the recorded actions to it.
func (d *Daemon) saveClaudeCTOSession(oldID, id string) error {
	if err := d.setCTOConversation("claude", id); err != nil {
		return err
	}
	_, err := d.st.db.Exec(`UPDATE cto_actions SET session_id=? WHERE (session_id='' OR session_id=?) AND harness='claude'`, id, oldID)
	return err
}

type claudeCTODeliverer interface {
	DeliverCTO(context.Context, protocol.SessionInfo, string, string) Result
	DeliverCTOSystem(context.Context, protocol.SessionInfo, string, string, string) Result
}

func (d *Daemon) claudeCTODeliverer() (claudeCTODeliverer, error) {
	a, ok := d.adapters["claude"].(claudeCTODeliverer)
	if !ok {
		return nil, errors.New("Claude adapter is not available")
	}
	return a, nil
}

func (d *Daemon) claudeCTOSession() (string, error) {
	return d.ctoConversation("claude")
}

// newConversation ends the Claude conversation. The gateway call runs without
// d.cto.mu (B12). It follows the retry rule of openCodeCTONew: the Claude run
// (root, session, model, ref) must be the one read before the call.
func (claudeCTOHarness) newConversation(ctx context.Context, d *Daemon) (any, error) {
	c := &d.claudeCTO
	for attempt := 1; ; attempt++ {
		d.cto.mu.Lock()
		session, model, ref, root := c.sessionID(), c.model, c.ref, c.root.Load()
		d.cto.mu.Unlock()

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

		d.cto.mu.Lock()
		if c.sessionID() != session || c.model != model || c.ref != ref || c.root.Load() != root {
			d.cto.mu.Unlock()
			if attempt == 1 {
				continue
			}
			return nil, errors.New("the CTO conversation changed while a new one was starting; try again")
		}
		stop := d.detachClaudeCTOLocked("new_conversation")
		d.cto.mu.Unlock()
		stop.run()
		if err = d.resetClaudeCTO(latest.ID); err != nil {
			return nil, err
		}
		return struct{}{}, nil
	}
}

// resetClaudeCTO records the graph id that the next conversation starts after
// and drops the stored conversation. The run is already detached and stopped;
// ctoDispatchMu keeps a send from storing a conversation in between.
func (d *Daemon) resetClaudeCTO(graphAfter int64) error {
	tx, err := d.st.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`DELETE FROM cto_actions WHERE session_id='' AND harness='claude'`); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO cto(id,session_id,claude_graph_after) VALUES(1,'',?) ON CONFLICT(id) DO UPDATE SET claude_graph_after=excluded.claude_graph_after`, graphAfter); err != nil {
		return err
	}
	if err = setCTOConversationExec(tx, "claude", ""); err != nil {
		return err
	}
	return tx.Commit()
}

func (claudeCTOHarness) events(ctx context.Context, d *Daemon, index int) (protocol.CTOEvents, error) {
	// The settings come from the gateway, so they are read before cto.mu.
	settings, err := d.ctoSettings(ctx, protocol.CTOSettingsRequest{})
	if err != nil {
		return protocol.CTOEvents{Messages: []json.RawMessage{}, Actions: []protocol.CTOAction{}}, err
	}
	return d.claudeCTOEvents(settings, index)
}

// claudeCTOEvents takes the settings from its caller, so one poll asks the
// gateway once.
func (d *Daemon) claudeCTOEvents(settings protocol.CTOSettings, index int) (protocol.CTOEvents, error) {
	out := protocol.CTOEvents{Messages: []json.RawMessage{}, Actions: []protocol.CTOAction{}, Model: settings.ClaudeModel}
	id, err := d.claudeCTOSession()
	if err != nil {
		return out, err
	}
	if err = d.st.db.QueryRow(`SELECT claude_graph_after FROM cto WHERE id=1`).Scan(&out.GraphAfter); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	rows, err := d.st.db.Query(`SELECT id,text,at FROM cto_actions WHERE session_id=? AND harness='claude' ORDER BY id`, id)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var a protocol.CTOAction
		if err = rows.Scan(&a.ID, &a.Text, &a.At); err != nil {
			rows.Close()
			return out, err
		}
		out.Actions = append(out.Actions, a)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, err
	}
	if id == "" {
		return out, nil
	}
	messages, err := d.ctoTranscript.read(filepath.Join(filepath.Dir(d.cfg.ClaudeSessionsDir), "projects"), id)
	if err != nil {
		return out, err
	}
	out.Next = len(messages)
	if index >= 0 && index < len(messages) {
		out.Messages = messages[index:]
	}
	return out, nil
}

// claudeCTOTranscript reads the whole CTO transcript from the start. The daemon
// uses a ctoTranscriptCache instead, which gives the same answer without
// parsing the lines it has already seen.
func claudeCTOTranscript(projects, id string) ([]json.RawMessage, error) {
	return new(ctoTranscriptCache).read(projects, id)
}

// ctoTranscriptCache keeps the parsed messages of the CTO transcript. The file
// is only appended to, so a call parses only the lines added since the last
// one. It starts over when the file is another file, got shorter, or no longer
// has the bytes it had at the end of the last complete line. It looks at the
// file and never at the clock: the answer is what a full parse gives.
type ctoTranscriptCache struct {
	mu       sync.Mutex
	path     string
	info     os.FileInfo
	offset   int64  // end of the last complete line that was parsed
	tail     []byte // the bytes just before offset
	lastCmd  string // command markup state at offset
	messages []json.RawMessage
	parsed   int // lines parsed so far, for tests
}

// ctoTranscriptTailCheck is how many bytes before the offset are compared to
// tell an appended file from a rewritten one.
const ctoTranscriptTailCheck = 256

func (c *ctoTranscriptCache) reset() {
	c.path, c.info, c.offset, c.tail, c.lastCmd, c.messages = "", nil, 0, nil, "", nil
}

// sameTail tells whether the file still holds the bytes the cache saw before
// its offset.
func (c *ctoTranscriptCache) sameTail(f *os.File) bool {
	if len(c.tail) == 0 {
		return c.offset == 0
	}
	buf := make([]byte, len(c.tail))
	_, err := f.ReadAt(buf, c.offset-int64(len(buf)))
	return err == nil && bytes.Equal(buf, c.tail)
}

func (c *ctoTranscriptCache) read(projects, id string) ([]json.RawMessage, error) {
	empty := []json.RawMessage{}
	if id == "" || filepath.Base(id) != id || strings.ContainsAny(id, "*?[]") {
		return empty, errors.New("invalid Claude session id")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var f *os.File
	var err error
	if c.path != "" && filepath.Dir(filepath.Dir(c.path)) == projects && filepath.Base(c.path) == id+".jsonl" {
		f, err = os.Open(c.path)
	}
	if f == nil || err != nil {
		matches, gerr := filepath.Glob(filepath.Join(projects, "*", id+".jsonl"))
		if gerr != nil || len(matches) == 0 {
			c.reset()
			return empty, gerr
		}
		if f, err = os.Open(matches[0]); err != nil {
			c.reset()
			return empty, err
		}
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		c.reset()
		return empty, err
	}
	if c.info == nil || !os.SameFile(c.info, info) || info.Size() < c.offset || !c.sameTail(f) {
		c.reset()
	}
	c.path, c.info = f.Name(), info
	if info.Size() == c.offset {
		return c.messages[:len(c.messages):len(c.messages)], nil
	}

	// Lines that end in a newline are kept. A last line without one may still
	// be written to: it is part of this answer, but not of what is kept.
	lastCmd := c.lastCmd
	var fresh []json.RawMessage
	var consumed int64
	partial := false
	sc := bufio.NewScanner(io.NewSectionReader(f, c.offset, info.Size()-c.offset))
	sc.Buffer(make([]byte, 0, 1<<16), 16<<20)
	sc.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		advance, token, err := bufio.ScanLines(data, atEOF)
		if token != nil {
			partial = advance == len(data) && data[len(data)-1] != '\n'
			if !partial {
				consumed += int64(advance)
			}
		}
		return advance, token, err
	})
	keptLen, keptCmd := 0, lastCmd
	for sc.Scan() {
		c.parsed++
		if m, ok := parseCTOTranscriptLine(sc.Bytes(), &lastCmd); ok {
			fresh = append(fresh, m)
		}
		if !partial {
			keptLen, keptCmd = len(fresh), lastCmd
		}
	}
	if err := sc.Err(); err != nil {
		// Same as a full parse: what was read, and the error.
		out := append(c.messages[:len(c.messages):len(c.messages)], fresh...)
		c.reset()
		return out, err
	}
	out := append(c.messages[:len(c.messages):len(c.messages)], fresh...)
	c.messages = append(c.messages, fresh[:keptLen]...)
	c.offset += consumed
	c.lastCmd = keptCmd
	c.tail = c.tail[:0]
	if c.offset > 0 {
		n := min(int64(ctoTranscriptTailCheck), c.offset)
		buf := make([]byte, n)
		if _, err := f.ReadAt(buf, c.offset-n); err != nil {
			c.reset()
			return out, nil
		}
		c.tail = buf
	}
	return out, nil
}

// parseCTOTranscriptLine turns one transcript line into a timeline message.
// lastCmd carries the command markup state from line to line.
func parseCTOTranscriptLine(raw []byte, lastCmd *string) (json.RawMessage, bool) {
	var line struct {
		Type      string `json:"type"`
		Timestamp string `json:"timestamp"`
		Side      bool   `json:"isSidechain"`
		Meta      bool   `json:"isMeta"`
		Message   struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(raw, &line) != nil || line.Side || line.Meta || (line.Type != "user" && line.Type != "assistant") {
		return nil, false
	}
	var text string
	if json.Unmarshal(line.Message.Content, &text) != nil {
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(line.Message.Content, &parts) != nil {
			return nil, false
		}
		for _, p := range parts {
			if p.Type == "text" {
				text += p.Text
			}
		}
	}
	if strings.TrimSpace(text) == "" {
		return nil, false
	}
	if line.Type == "user" && strings.HasPrefix(text, "<cross-session-message ") {
		if _, body, ok := strings.Cut(text, ">\n"); ok {
			if owner, _, ok := strings.Cut(body, "\n\n[agent-net]"); ok {
				text = owner
			} else if prompt, ok := strings.CutSuffix(body, "\n</cross-session-message>"); ok && strings.HasPrefix(prompt, "[agent-net: ") {
				// agent-net's own labelled prompt reads back as the form the
				// timeline drops (ctoSystemPromptText).
				text = prompt
			}
		}
	}
	clean, newCmd, _ := claudetext.CleanCommandMarkup(text, *lastCmd)
	if newCmd != "" {
		*lastCmd = newCmd
	}
	text = clean
	if strings.TrimSpace(text) == "" {
		return nil, false
	}
	var millis int64
	if at, err := time.Parse(time.RFC3339Nano, line.Timestamp); err == nil {
		millis = at.UnixMilli()
	}
	b, _ := json.Marshal(map[string]any{"type": line.Type, "text": text, "time": map[string]int64{"created": millis}})
	return b, true
}
