package harnesses

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/niparis/agent-net/internal/protocol"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ErrModelsUnknown marks a live model list that could not be read because the
// harness printed no models or its process was killed. A caller may serve its
// last good list or leave an exact model id unchecked.
var ErrModelsUnknown = errors.New("model list unknown")

type unknownModelsError struct{ err error }

func (e *unknownModelsError) Error() string { return e.err.Error() }
func (e *unknownModelsError) Unwrap() error { return e.err }
func (e *unknownModelsError) Is(target error) bool {
	return target == ErrModelsUnknown
}

func markModelsUnknown(err error) error {
	if err == nil || errors.Is(err, ErrModelsUnknown) {
		return err
	}
	return &unknownModelsError{err: err}
}

func modelsRunUnknown(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return true
		}
	}
	return strings.Contains(strings.ToLower(err.Error()), "signal: killed")
}

// Model lists for the harnesses (decision 0002, W17). OpenCode prints its list
// with `opencode models`. Pi prints a table with `pi --list-models`. Codex's
// app server answers the JSON-RPC method model/list on its stdio transport.
// Claude Code has no list command, and agent-net keeps no table of its names:
// Claude Code takes the name it is given and checks it itself.
//
// A harness whose list cannot be read reports the harness's own output in an
// error, and a loose model name for it is passed through as the caller gave it.

// ParsePiModels reads the table of `pi --list-models`:
//
//	provider  model        context  max-out  thinking  images
//	openai    gpt-5        400K     128K     yes       yes
//
// The result is "provider/model", sorted, without duplicates and at most
// MaxModels long. It is nil when no model is found.
func ParsePiModels(out string) []string {
	seen := map[string]bool{}
	var models []string
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || f[0] == "provider" || f[1] == "model" {
			continue
		}
		id := f[0] + "/" + f[1]
		if len(id) > maxModelLen || strings.ContainsAny(id, " \t") || seen[id] {
			continue
		}
		seen[id] = true
		models = append(models, id)
	}
	sort.Strings(models)
	if len(models) > MaxModels {
		models = models[:MaxModels]
	}
	if len(models) == 0 {
		return nil
	}
	return models
}

// codexModel is one entry of the app server's model/list result. id is the
// name Codex takes in thread/start; model is kept as a fallback for an older
// server.
type codexModel struct {
	ID            string `json:"id"`
	Model         string `json:"model"`
	DefaultEffort string `json:"defaultReasoningEffort"`
}

type codexModelList struct {
	Data       []codexModel `json:"data"`
	NextCursor string       `json:"nextCursor"`
}

type codexRPCResult struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// syncBuffer is a bytes.Buffer that can be read while a process still writes
// to it. exec copies a non-file Stderr from its own goroutine, which only Wait
// joins, so codexModels must not read a plain buffer to report a failure before
// it waits.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// codexModels asks `codex app-server` (stdio) for its model list. It says
// initialize, then model/list, and follows nextCursor. A failure returns the
// server's own stderr in the error. The caller's context bounds the whole call.
func codexModels(ctx context.Context, path, searchPATH string) ([]string, map[string]string, error) {
	cmd := exec.CommandContext(ctx, path, "app-server")
	cmd.Dir = os.TempDir()
	cmd.Env = append(os.Environ(), "PATH="+filepath.Dir(path)+string(os.PathListSeparator)+searchPATH)
	cmd.WaitDelay = 500 * time.Millisecond // as in runProgram
	var stderr syncBuffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("codex app-server: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("codex app-server: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("codex app-server: %w", err)
	}
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			stdin.Close()
			if cmd.Process != nil {
				cmd.Process.Kill()
			}
			cmd.Wait()
		})
	}
	defer stop()
	fail := func(what string) ([]string, map[string]string, error) {
		// Wait joins the stderr copier before we report the server's reason.
		stop()
		if detail := harnessOutput(stderr.String()); detail != "" {
			return nil, nil, fmt.Errorf("codex app-server %s: %s", what, detail)
		}
		return nil, nil, fmt.Errorf("codex app-server %s", what)
	}
	enc := json.NewEncoder(stdin)
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	if err := enc.Encode(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{
		"clientInfo":   map[string]any{"name": "agent-net", "version": "model-list"},
		"capabilities": map[string]any{"experimentalApi": true},
	}}); err != nil {
		return fail("closed its input")
	}
	if _, ok := readCodexAnswer(sc, 1); !ok {
		return fail("did not answer initialize")
	}
	if err := enc.Encode(map[string]any{"method": "initialized"}); err != nil {
		return fail("closed its input")
	}

	seen := map[string]bool{}
	var models []string
	efforts := map[string]string{}
	cursor := ""
	nextID := 2
	for page := 0; page < 20 && len(models) < MaxModels; page++ {
		params := map[string]any{"includeHidden": true, "limit": 200}
		if cursor != "" {
			params["cursor"] = cursor
		}
		reqID := nextID
		nextID++
		if err := enc.Encode(map[string]any{"id": reqID, "method": "model/list", "params": params}); err != nil {
			return fail("closed its input")
		}
		res, ok := readCodexAnswer(sc, reqID)
		if !ok {
			return fail("did not answer model/list")
		}
		var list codexModelList
		if json.Unmarshal(res, &list) != nil {
			return fail("gave a bad model/list answer")
		}
		for _, m := range list.Data {
			id := strings.TrimSpace(m.ID)
			if id == "" {
				id = strings.TrimSpace(m.Model)
			}
			if id == "" || len(id) > maxModelLen || strings.ContainsAny(id, " \t\n\r") || seen[id] {
				continue
			}
			seen[id] = true
			models = append(models, id)
			if _, level := protocol.SplitModelLevel("m:" + m.DefaultEffort); level != "" {
				efforts[id] = level
			}
		}
		cursor = list.NextCursor
		if cursor == "" {
			break
		}
	}
	sort.Strings(models)
	if len(models) > MaxModels {
		models = models[:MaxModels]
	}
	if len(models) == 0 {
		return fail("listed no models")
	}
	return models, efforts, nil
}

// readCodexAnswer reads lines until the answer with the wanted id. Server
// notifications and answers to initialize are skipped.
func readCodexAnswer(sc *bufio.Scanner, id int) (json.RawMessage, bool) {
	for sc.Scan() {
		var m codexRPCResult
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		if m.ID != id {
			continue
		}
		if m.Error != nil {
			return nil, false
		}
		if len(m.Result) == 0 {
			continue
		}
		return m.Result, true
	}
	return nil, false
}

// ListModels reads a harness's model list right now, with the same bounded
// probe the detector uses. A failure, including an empty read, returns the
// harness's own output in the error. Claude has no list. The caller's
// context bounds the opencode, pi, agy and codex reads with ModelsTimeout.
func ListModels(ctx context.Context, name, path string, o Options) ([]string, error) {
	s := prepare(ctx, &o)
	switch name {
	case "claude":
		return nil, nil
	case "opencode":
		mctx, cancel := context.WithTimeout(ctx, ModelsTimeout)
		defer cancel()
		out, err := o.Run(mctx, path, "models")
		if err != nil {
			werr := withHarnessOutput(fmt.Errorf("opencode models: %w", err), out)
			if modelsRunUnknown(mctx, err) {
				return nil, markModelsUnknown(werr)
			}
			return nil, werr
		}
		models := ParseModels(out)
		if len(models) == 0 {
			return nil, markModelsUnknown(withHarnessOutput(errors.New("opencode models listed no models"), out))
		}
		return models, nil
	case "pi":
		mctx, cancel := context.WithTimeout(ctx, ModelsTimeout)
		defer cancel()
		out, err := o.Run(mctx, path, "--list-models")
		if err != nil {
			werr := withHarnessOutput(fmt.Errorf("pi --list-models: %w", err), out)
			if modelsRunUnknown(mctx, err) {
				return nil, markModelsUnknown(werr)
			}
			return nil, werr
		}
		models := ParsePiModels(out)
		if len(models) == 0 {
			return nil, markModelsUnknown(withHarnessOutput(errors.New("pi --list-models listed no models"), out))
		}
		return models, nil
	case "agy":
		mctx, cancel := context.WithTimeout(ctx, ModelsTimeout)
		defer cancel()
		models, _, err := agyModels(mctx, path, s.path)
		if err != nil && (errors.Is(err, context.DeadlineExceeded) || modelsRunUnknown(mctx, err)) {
			return nil, markModelsUnknown(err)
		}
		return models, err
	case "cursor":
		mctx, cancel := context.WithTimeout(ctx, ModelsTimeout)
		defer cancel()
		models, _, err := cursorModels(mctx, path, s.path)
		if err != nil && (errors.Is(err, context.DeadlineExceeded) || modelsRunUnknown(mctx, err)) {
			return nil, markModelsUnknown(err)
		}
		return models, err
	case "codex":
		mctx, cancel := context.WithTimeout(ctx, ModelsTimeout)
		defer cancel()
		models, _, err := codexModels(mctx, path, s.path)
		if err != nil && (errors.Is(err, context.DeadlineExceeded) || modelsRunUnknown(mctx, err)) {
			return nil, markModelsUnknown(err)
		}
		return models, err
	}
	return nil, fmt.Errorf("unknown harness %q", name)
}

// harnessOutput keeps a harness's failure text short enough for one error
// line, with its whitespace collapsed.
func harnessOutput(out string) string {
	text := strings.Join(strings.Fields(out), " ")
	if len(text) > 300 {
		text = text[:300] + "..."
	}
	return text
}

// withHarnessOutput adds the harness's own words to an error when there are
// any, so a login or quota message reaches the owner.
func withHarnessOutput(err error, out string) error {
	if detail := harnessOutput(out); detail != "" {
		return fmt.Errorf("%w: %s", err, detail)
	}
	return err
}

// ParseAgyModels reads the output of `agy models`: a first line "Fetching
// available models...", then one "<id>\t<label>" per line. The id is kept as
// printed: the effort is part of it (gemini-3.8-flash-low), not a suffix.
// Other lines are ignored. The result is sorted, without duplicates and at
// most MaxModels long. It is nil when no model is found.
func ParseAgyModels(out string) []string {
	seen := map[string]bool{}
	var models []string
	for _, line := range strings.Split(out, "\n") {
		i := strings.IndexByte(line, '\t')
		if i <= 0 {
			continue
		}
		id := strings.TrimSpace(line[:i])
		if id == "" || len(id) > maxModelLen || strings.ContainsAny(id, " \t") || seen[id] {
			continue
		}
		seen[id] = true
		models = append(models, id)
	}
	sort.Strings(models)
	if len(models) > MaxModels {
		models = models[:MaxModels]
	}
	if len(models) == 0 {
		return nil
	}
	return models
}

// agyModels reads the model list of Antigravity (agy). The list arrives only
// when the machine is signed in, so this is also the sign-in check: a list
// means "yes", a signed-out message means "no", and a failure or timeout leaves
// the state unknown ("") rather than guessing. A failure returns the harness's
// own output in the error. The caller's context bounds the whole read. Account
// details in the output are never kept.
func agyModels(ctx context.Context, path, searchPATH string) ([]string, string, error) {
	cmd := exec.CommandContext(ctx, path, "models")
	cmd.Env = append(os.Environ(), "PATH="+filepath.Dir(path)+string(os.PathListSeparator)+searchPATH)
	cmd.WaitDelay = 500 * time.Millisecond // as in runProgram
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	text := out.String()
	if agySignedOut(text) {
		return nil, "no", withHarnessOutput(errors.New("agy is not signed in"), text)
	}
	if models := ParseAgyModels(text); len(models) > 0 {
		return models, "yes", nil
	}
	if runErr != nil {
		return nil, "", withHarnessOutput(fmt.Errorf("agy models: %w", runErr), text)
	}
	return nil, "", withHarnessOutput(errors.New("agy models listed no models"), text)
}

// agySignedOut matches the messages agy prints when it has no usable login.
func agySignedOut(out string) bool {
	lower := strings.ToLower(out)
	for _, marker := range []string{"not logged in", "not signed in", "logged out", "login required", "log in to", "sign in to", "please log in", "please sign in", "no credentials", "unauthenticated", "not authenticated", "authentication required"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// stripANSI removes terminal escape sequences from CLI output.
func stripANSI(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			i += 2
			for i < len(s) && (s[i] < 0x40 || s[i] > 0x7e) {
				i++
			}
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// ParseCursorModels reads the output of `cursor-agent --list-models`:
// lines of the form "<slug> - <label>" (or "<slug>\t<label>") after a header
// such as "Available models". Other lines are ignored. The result is sorted,
// without duplicates, capped at MaxModels, and nil when no model is found.
func ParseCursorModels(out string) []string {
	seen := map[string]bool{}
	var models []string
	for _, raw := range strings.Split(stripANSI(out), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		var id string
		if i := strings.Index(line, " - "); i > 0 {
			id = strings.TrimSpace(line[:i])
		} else if i := strings.IndexByte(line, '\t'); i > 0 {
			id = strings.TrimSpace(line[:i])
		} else {
			continue
		}
		if id == "" || len(id) > maxModelLen || strings.ContainsAny(id, " \t:/\\") || strings.HasPrefix(id, "-") || seen[id] {
			continue
		}
		seen[id] = true
		models = append(models, id)
	}
	sort.Strings(models)
	if len(models) > MaxModels {
		models = models[:MaxModels]
	}
	if len(models) == 0 {
		return nil
	}
	return models
}

// cursorModels reads the model list of Cursor CLI (`cursor-agent --list-models`).
// It needs a sign-in, so it doubles as the sign-in probe: a list means "yes",
// a signed-out message means "no", and any other failure or timeout leaves the
// state unknown (""). Account details are never kept.
func cursorModels(ctx context.Context, path, searchPATH string) ([]string, string, error) {
	cmd := exec.CommandContext(ctx, path, "--list-models")
	cmd.Env = append(os.Environ(), "PATH="+filepath.Dir(path)+string(os.PathListSeparator)+searchPATH)
	cmd.WaitDelay = 500 * time.Millisecond
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	text := out.String()
	if agySignedOut(text) {
		return nil, "no", withHarnessOutput(errors.New("cursor-agent is not signed in"), text)
	}
	if models := ParseCursorModels(text); len(models) > 0 {
		return models, "yes", nil
	}
	if runErr != nil {
		return nil, "", withHarnessOutput(fmt.Errorf("cursor-agent --list-models: %w", runErr), text)
	}
	return nil, "", withHarnessOutput(errors.New("cursor-agent --list-models listed no models"), text)
}
