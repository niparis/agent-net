package claude

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/daemon"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/providererr"
)

// modeOfKind maps the "kind" field of ~/.claude/sessions/<pid>.json to a mode.
// Claude Code 2.1.312 writes one of "interactive", "bg", "daemon" and
// "daemon-worker" (they are the values its session file schema accepts).
// Only "interactive" is a session a person has open in a terminal or app.
// A file without a kind (an older Claude Code) gives "unknown".
func modeOfKind(kind string) string {
	switch kind {
	case "":
		return protocol.ModeUnknown
	case "interactive":
		return protocol.ModeForeground
	}
	return protocol.ModeBackground
}

// ---- model from the transcript ----

// Reading the model costs one stat per session per poll. The file is only
// read again when its size or time changed, and then only from the end, in
// blocks, until the last assistant entry is found.
const (
	tailBlock    = 64 << 10
	tailMaxBytes = 8 << 20
)

var dirBad = regexp.MustCompile(`[^A-Za-z0-9]`)

// transcriptDir is the folder name Claude Code uses for a working folder: every
// character that is not a letter or digit becomes "-".
func transcriptDir(cwd string) string { return dirBad.ReplaceAllString(cwd, "-") }

type modelEntry struct {
	path   string
	size   int64
	mtime  time.Time
	model  string
	exited bool
	limit  providererr.Limited
	turn   daemon.TurnEnd
	turned bool // turn is known: the transcript has an answer
}

// modelReader finds the model and final exit command of a Claude Code session.
// It reads the last assistant model and main conversation entry, and keeps no
// transcript text.
type modelReader struct {
	projects string // ~/.claude/projects

	mu    sync.Mutex
	cache map[string]modelEntry // session ID -> last result
	waits map[string]waitEntry  // session ID -> last pending tool call (wait.go)

	pages pageCache // conversation pages (text.go)
}

func newModelReader(projectsDir string) *modelReader {
	return &modelReader{projects: projectsDir, cache: map[string]modelEntry{}, waits: map[string]waitEntry{}}
}

// transcript returns the path of the session's transcript, or "".
func (r *modelReader) transcript(sessionID, cwd string) string {
	name := sessionID + ".jsonl"
	if cwd != "" {
		p := filepath.Join(r.projects, transcriptDir(cwd), name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	// The folder name rule may differ in another Claude Code version, or the
	// session may have moved. A path found before saves the search.
	r.mu.Lock()
	known := r.cache[sessionID].path
	r.mu.Unlock()
	if known != "" {
		if _, err := os.Stat(known); err == nil {
			return known
		}
	}
	// Look in every project folder.
	m, _ := filepath.Glob(filepath.Join(r.projects, "*", name))
	if len(m) > 0 {
		return m[0]
	}
	return ""
}

// Model returns the model of the session, or "" when the transcript is missing
// or has no assistant entry yet. It keeps the last known model if a read fails.
func (r *modelReader) Model(sessionID, cwd string) string {
	r.mu.Lock()
	prev, had := r.cache[sessionID]
	r.mu.Unlock()
	path := prev.path
	if path == "" {
		path = r.transcript(sessionID, cwd)
	}
	if path == "" {
		return prev.model
	}
	fi, err := os.Stat(path)
	if err != nil {
		// Gone or moved: look again next time.
		r.mu.Lock()
		delete(r.cache, sessionID)
		r.mu.Unlock()
		return prev.model
	}
	if had && fi.Size() == prev.size && fi.ModTime().Equal(prev.mtime) {
		return prev.model
	}
	model, found := lastModel(path, fi.Size())
	if !found {
		model = prev.model
	}
	turn, turned := transcriptTurn(path, fi.Size())
	r.mu.Lock()
	r.cache[sessionID] = modelEntry{path: path, size: fi.Size(), mtime: fi.ModTime(), model: model, exited: transcriptExited(path, fi.Size()), limit: turnLimit(turn), turn: turn, turned: turned}
	r.mu.Unlock()
	return model
}

// Exited reports a final /exit command in the main conversation. The result
// shares the model cache, so unchanged transcripts are not read again.
func (r *modelReader) Exited(sessionID, cwd string) bool {
	r.Model(sessionID, cwd)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cache[sessionID].exited
}

// Limit returns the provider usage limit the session's newest answer reported,
// or the zero value. It shares the cache of Model, so an unchanged transcript
// is not read again.
func (r *modelReader) Limit(sessionID, cwd string) providererr.Limited {
	r.Model(sessionID, cwd)
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cache[sessionID].limit
}

// Turn returns how the session's newest answered turn went; ok is false when
// it has none. It shares the cache of Model.
func (r *modelReader) Turn(sessionID, cwd string) (t daemon.TurnEnd, ok bool) {
	r.Model(sessionID, cwd)
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.cache[sessionID]
	return e.turn, e.turned
}

// LastWrite returns when the session's transcript was last written, or the
// zero time when there is none. It says when the session last did something,
// which a restart of the daemon does not change.
func (r *modelReader) LastWrite(sessionID, cwd string) time.Time {
	path := r.transcript(sessionID, cwd)
	if path == "" {
		return time.Time{}
	}
	fi, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

// forget drops the cache of sessions that are not in keep.
func (r *modelReader) forget(keep map[string]bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id := range r.cache {
		if !keep[id] {
			delete(r.cache, id)
		}
	}
	for id := range r.waits {
		if !keep[id] {
			delete(r.waits, id)
		}
	}
}

// lastModel reads path from the end and returns the "model" of the newest
// assistant entry that has one. Entries of sub-agents (isSidechain) and
// Claude Code's own placeholder model ("<synthetic>") are skipped.
func lastModel(path string, size int64) (string, bool) {
	return lastTranscriptMatch(path, size, modelOfLine)
}

// lastTranscriptMatch returns the first match, newest line first.
func lastTranscriptMatch(path string, size int64, match func([]byte) (string, bool)) (string, bool) {
	var out string
	found := scanTail(path, size, func(line []byte) bool {
		m, ok := match(line)
		if ok {
			out = m
		}
		return ok
	})
	return out, found
}

// scanTail reads path from the end, in blocks of growing size, and gives each
// complete line to visit, newest first, until visit returns true (scanTail
// then returns true) or tailMaxBytes were read.
func scanTail(path string, size int64, visit func(line []byte) bool) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	// tail holds the bytes from offset to the end of what has been read. The
	// first line in it may be cut off, so it is only used when a newline
	// comes before it or the start of the file was reached.
	var tail []byte
	end := size
	block := int64(tailBlock)
	for read := int64(0); end > 0 && read < tailMaxBytes; {
		start := max(end-min(block, tailMaxBytes-read), 0)
		block *= 2 // a long line needs fewer rounds
		buf := make([]byte, end-start)
		if _, err := f.ReadAt(buf, start); err != nil && err != io.EOF {
			return false
		}
		read += int64(len(buf))
		tail = append(buf, tail...)
		end = start
		lines := bytes.Split(tail, []byte("\n"))
		first := 0
		if end > 0 {
			first = 1 // lines[0] may be cut off; the next block completes it
		}
		for i := len(lines) - 1; i >= first; i-- {
			if visit(lines[i]) {
				return true
			}
		}
		if end > 0 {
			// Keep only the unfinished first line for the next round.
			tail = lines[0]
		}
	}
	return false
}

var assistantMark = []byte(`"assistant"`)

// modelOfLine reads the model of one transcript line if it is an assistant
// entry of the main conversation.
func modelOfLine(line []byte) (string, bool) {
	if !bytes.Contains(line, assistantMark) {
		return "", false
	}
	var e struct {
		Type        string `json:"type"`
		IsSidechain bool   `json:"isSidechain"`
		Message     struct {
			Model string `json:"model"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &e) != nil || e.Type != "assistant" || e.IsSidechain {
		return "", false
	}
	m := e.Message.Model
	if m == "" || m[0] == '<' {
		return "", false
	}
	return protocol.CleanModel(m), true
}

// transcriptTurn reads how the newest answered turn of the main conversation
// went, from its newest assistant entry. ok is false when there is none. After
// an API error it reads on to learn whether the model ever answered; a
// transcript too long to read whole counts as answered.
func transcriptTurn(path string, size int64) (t daemon.TurnEnd, ok bool) {
	stopped := scanTail(path, size, func(line []byte) bool {
		if ok {
			_, answered := modelOfLine(line)
			return answered
		}
		if !bytes.Contains(line, assistantMark) {
			return false
		}
		var e struct {
			Type        string    `json:"type"`
			IsSidechain bool      `json:"isSidechain"`
			IsAPIError  bool      `json:"isApiErrorMessage"`
			Error       any       `json:"error"`
			Timestamp   time.Time `json:"timestamp"`
			Message     struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil || e.Type != "assistant" || e.IsSidechain {
			return false
		}
		ok = true
		if !e.IsAPIError {
			return true
		}
		code, _ := e.Error.(string)
		t.Error = strings.TrimSpace(contentText(e.Message.Content))
		if t.Error == "" {
			t.Error = code
		}
		if t.Error == "" {
			t.Error = "API error"
		}
		t.ModelRefused = code == protocol.StartErrorModelRefused || providererr.ModelRefused(t.Error)
		if t.At = e.Timestamp; t.At.IsZero() {
			t.At = time.Now()
		}
		return false
	})
	t.First = t.Error != "" && !stopped && size <= tailMaxBytes
	return t, ok
}

// turnLimit is the usage or rate limit the turn's error names. It ends at the
// reset the error text gives, counted from the entry's own time.
func turnLimit(t daemon.TurnEnd) providererr.Limited {
	l, _ := providererr.Limit(t.Error, t.At)
	return l
}

// transcriptExited ignores bookkeeping and local command output after /exit.
// A later user or assistant entry makes the conversation enterable again.
func transcriptExited(path string, size int64) bool {
	command, _ := lastTranscriptMatch(path, size, func(line []byte) (string, bool) {
		var e struct {
			Type        string `json:"type"`
			IsSidechain bool   `json:"isSidechain"`
			IsMeta      bool   `json:"isMeta"`
			Message     struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil || e.IsSidechain || e.IsMeta {
			return "", false
		}
		if e.Type == "assistant" {
			return "", true
		}
		if e.Type != "user" {
			return "", false
		}
		var text string
		if json.Unmarshal(e.Message.Content, &text) != nil {
			var blocks []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if json.Unmarshal(e.Message.Content, &blocks) != nil {
				return "", true
			}
			for _, b := range blocks {
				if b.Type == "text" {
					text += b.Text
				}
			}
		}
		text = strings.TrimSpace(text)
		if strings.HasPrefix(text, "<local-command-stdout>") || strings.HasPrefix(text, "<local-command-stderr>") {
			return "", false
		}
		if text == "/exit" || ((strings.HasPrefix(text, "<command-message>") || strings.HasPrefix(text, "<command-name>")) && strings.Contains(text, "<command-name>/exit</command-name>")) {
			return "exit", true
		}
		return "", true
	})
	return command == "exit"
}
