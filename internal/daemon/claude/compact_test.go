package claude

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
	"github.com/niparis/agent-net/internal/testpty"
)

// fakeCompactOutput appends the entries a real /compact writes to a
// transcript: the compact boundary, the summary, the local command entries
// (isMeta caveat, /compact command, its stdout) and an attachment. Checked
// against real transcripts; the JSON here is synthetic.
const fakeCompactOutput = "printf '%s\\n' " +
	"'{\"type\":\"system\",\"subtype\":\"compact_boundary\",\"compactMetadata\":{\"trigger\":\"manual\",\"preTokens\":300000,\"postTokens\":20000}}' " +
	"'{\"type\":\"user\",\"isCompactSummary\":true,\"message\":{\"role\":\"user\",\"content\":\"This session is being continued from a previous conversation.\"}}' " +
	"'{\"type\":\"user\",\"isMeta\":true,\"message\":{\"role\":\"user\",\"content\":\"<local-command-caveat>The command below was run directly in Claude Code, not sent to you as a message.</local-command-caveat>\"}}' " +
	"'{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"<command-name>/compact</command-name> <command-message>compact</command-message> <command-args></command-args>\"}}' " +
	"'{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"<local-command-stdout>Compacted (ctrl+o to see full summary)</local-command-stdout>\"}}' " +
	"'{\"type\":\"attachment\",\"attachment\":{\"type\":\"file\"}}' " +
	">> \"$COMPACT_TRANSCRIPT\"\n"

// compactPromptWait is how long the fake claude gets to start and print its
// prompt. The product's default is 30s. A fixed 100ms raced the fake process
// startup on a loaded CI machine and failed TestIdleCompact/eligible with
// "attach prompt timeout", so success cases use a bound well above startup.
// The prompt-timeout case keeps a short deadline because it tests that deadline.
const compactPromptWait = 5 * time.Second

// compactWait is how long the daemon may take to see the compact boundary in a
// case that expects one. The product default is 5 minutes, and the daemon
// polls the transcript, so it returns as soon as the boundary lands: this
// bound only catches a real hang. A fixed 1s raced the fake attach's own work
// on a loaded machine, and two of five local runs of TestIdleCompact failed on
// a shell subtest with "new boundaries=0, want 1" and "compact boundary:
// context deadline exceeded". The case that tests the deadline keeps a short
// one.
const compactWait = 5 * time.Second

func TestIdleCompact(t *testing.T) {
	testpty.Skip(t)
	for _, tc := range []struct {
		name, status, kind                   string
		tokens                               int
		model                                string
		age                                  time.Duration
		attached, noPrompt, scanError, noJob bool
		worker                               bool
		cto                                  bool // the job bound as the CTO's Claude conversation
		repo                                 string
		repoThreshold                        int
		agentThreshold                       int           // agent-level threshold, for the CTO
		clients                              string        // ps output; the clients' pids are asked to the host
		viewing                              bool          // the host says the client's herdr pane is focused, or outside herdr
		hold                                 time.Duration // the fake stalls before its start marker, as a slow attach does
		slowCompact                          time.Duration // the fake stalls after its command, before it writes the transcript
		compactDeadline                      time.Duration // the daemon's budget for the boundary; compactWait by default
		starts                               int           // attach clients expected to start; 0 means want
		wantLog                              string
		wantScans                            int // herdr scans: none when no candidate passes the token check
		want                                 int
	}{
		{name: "idle inside the anthropic window", status: "idle", kind: "bg", tokens: 300000, age: 10 * time.Minute},
		{name: "idle past the anthropic window", status: "idle", kind: "bg", tokens: 300000, age: 55 * time.Minute, want: 1, wantLog: "event=idle_compact session=test result=ok"},
		{name: "fill before idle", status: "idle", kind: "bg", tokens: 850000, model: "claude-sonnet-5", age: 4 * time.Minute, want: 1, wantLog: "event=idle_compact session=test result=ok"},
		{name: "fill with no idle time", status: "idle", kind: "bg", tokens: 850000, model: "claude-sonnet-5", age: 0, want: 1, wantLog: "event=idle_compact session=test result=ok"},
		{name: "repo threshold blocks fill", status: "idle", kind: "bg", tokens: 850000, model: "claude-sonnet-5", age: 4 * time.Minute, repo: "shop", repoThreshold: 90},
		{name: "repo threshold allows fill", status: "idle", kind: "bg", tokens: 750000, model: "claude-sonnet-5", age: 4 * time.Minute, repo: "shop", repoThreshold: 70, want: 1, wantLog: "event=idle_compact session=test result=ok"},
		{name: "worker is never compacted", status: "idle", kind: "bg", tokens: 850000, model: "claude-sonnet-5", age: 4 * time.Minute, worker: true},
		{name: "busy", status: "busy", kind: "bg", tokens: 300000, age: time.Hour},
		{name: "busy fill", status: "busy", kind: "bg", tokens: 850000, model: "claude-sonnet-5", age: 4 * time.Minute},
		// Shell means the main thread is between turns while a background task runs.
		{name: "shell idle past the anthropic window", status: "shell", kind: "bg", tokens: 300000, age: time.Hour, want: 1, wantLog: "event=idle_compact session=test result=ok"},
		{name: "shell fill before idle", status: "shell", kind: "bg", tokens: 850000, model: "claude-sonnet-5", age: 4 * time.Minute, want: 1, wantLog: "event=idle_compact session=test result=ok"},
		{name: "interactive", status: "idle", kind: "interactive", tokens: 300000, age: time.Hour},
		{name: "attached is still skipped without the CTO", status: "idle", kind: "bg", tokens: 300000, age: time.Hour, attached: true, wantLog: "event=idle_compact session=test result=skipped:viewing"},
		{name: "CTO compacts while the owner has the pane open", status: "idle", kind: "bg", tokens: 300000, age: time.Hour, attached: true, cto: true, want: 1, wantLog: "event=idle_compact session=test result=ok"},
		{name: "CTO ignores the idle token floor", status: "idle", kind: "bg", tokens: 100000, age: time.Hour, cto: true, want: 1, wantLog: "event=idle_compact session=test result=ok"},
		{name: "CTO fill at its agent threshold", status: "idle", kind: "bg", tokens: 500000, model: "claude-sonnet-5", age: 4 * time.Minute, cto: true, agentThreshold: 50, want: 1, wantLog: "event=idle_compact session=test result=ok"},
		{name: "CTO fill at its code default", status: "idle", kind: "bg", tokens: 500000, model: "claude-sonnet-5", age: 4 * time.Minute, cto: true, want: 1, wantLog: "event=idle_compact session=test result=ok"},
		{name: "CTO stored threshold wins over the code default", status: "idle", kind: "bg", tokens: 500000, model: "claude-sonnet-5", age: 4 * time.Minute, cto: true, agentThreshold: 90},
		{name: "small", status: "idle", kind: "bg", tokens: 199999, age: time.Hour},
		{name: "recent", status: "idle", kind: "bg", tokens: 300000, age: 4 * time.Minute},
		{name: "idle trigger is fixed on", status: "idle", kind: "bg", tokens: 300000, age: time.Hour, want: 1, wantLog: "event=idle_compact session=test result=ok"},
		{name: "process scan failure", status: "idle", kind: "bg", tokens: 300000, age: time.Hour, scanError: true},
		{name: "missing job ID", status: "idle", kind: "bg", tokens: 300000, age: time.Hour, noJob: true},
		{name: "attach client in an unfocused herdr pane", status: "idle", kind: "bg", tokens: 300000, age: time.Hour, clients: "77 claude attach job-test", want: 1, wantLog: "event=idle_compact session=test result=ok", wantScans: 2},
		{name: "attach client in a focused herdr pane or outside herdr", status: "idle", kind: "bg", tokens: 300000, age: time.Hour, clients: "77 claude attach job-test", viewing: true, wantLog: "event=idle_compact session=test result=skipped:viewing", wantScans: 2},
		{name: "small context is logged once", status: "idle", kind: "bg", tokens: 100000, age: time.Hour, wantLog: "event=idle_compact session=test result=skipped:small_context"},
		{name: "prompt timeout", status: "idle", kind: "bg", tokens: 300000, age: time.Hour, noPrompt: true, hold: time.Second, wantLog: "event=idle_compact session=test result=error"},
		// The fake stalls between its command and the transcript write, the way
		// a loaded machine delayed a shell subtest.
		{name: "slow attach still compacts", status: "idle", kind: "bg", tokens: 300000, age: time.Hour, slowCompact: 1100 * time.Millisecond, want: 1, wantLog: "event=idle_compact session=test result=ok"},
		{name: "compact deadline", status: "idle", kind: "bg", tokens: 300000, age: time.Hour, slowCompact: time.Second, compactDeadline: 100 * time.Millisecond, starts: 1, wantLog: "event=idle_compact session=test result=error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			sessions := filepath.Join(dir, "sessions")
			t.Setenv("AGENT_NET_CLAUDE_SESSIONS_DIR", sessions)
			projects := filepath.Join(dir, "projects")
			if err := os.MkdirAll(sessions, 0700); err != nil {
				t.Fatal(err)
			}
			td := filepath.Join(projects, transcriptDir(dir))
			if err := os.MkdirAll(td, 0700); err != nil {
				t.Fatal(err)
			}
			transcript := filepath.Join(td, "test.jsonl")
			before := fmt.Sprintf("{\"type\":\"system\",\"subtype\":\"compact_boundary\"}\n{\"type\":\"assistant\",\"message\":{\"model\":%q,\"usage\":{\"input_tokens\":10,\"cache_creation_input_tokens\":20,\"cache_read_input_tokens\":%d}}}\n", tc.model, tc.tokens-30)
			if err := os.WriteFile(transcript, []byte(before), 0600); err != nil {
				t.Fatal(err)
			}
			sf := filepath.Join(sessions, fmt.Sprintf("%d.json", os.Getpid()))
			if err := os.WriteFile(sf, []byte(fmt.Sprintf(`{"pid":%d,"sessionId":"test","cwd":%q,"kind":%q,"jobId":"job-test","status":%q}`, os.Getpid(), dir, tc.kind, tc.status)), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.noJob {
				raw, _ := os.ReadFile(sf)
				if err := os.WriteFile(sf, []byte(strings.Replace(string(raw), "job-test", "", 1)), 0600); err != nil {
					t.Fatal(err)
				}
			}
			started := time.Now()
			now := started
			old := now.Add(-tc.age - time.Second)
			for _, p := range []string{sf, transcript} {
				if err := os.Chtimes(p, old, old); err != nil {
					t.Fatal(err)
				}
			}
			bin := filepath.Join(dir, "claude")
			script := "#!/bin/sh\nstty -echo\n"
			if tc.hold > 0 {
				// A slow attach has not reached its start marker when the
				// daemon's prompt deadline fires, which is what CI saw.
				script += fmt.Sprintf("sleep %g\n", tc.hold.Seconds())
			}
			script += "printf x >> \"$COMPACT_STARTS\"\n"
			if !tc.noPrompt {
				script += "printf '❯'\n"
			}
			script += "IFS= read -r line\n[ \"$1\" = attach ] && [ \"$2\" = job-test ] && [ \"$line\" = \"$COMPACT_WANT\" ] || exit 12\n"
			if tc.slowCompact > 0 {
				script += fmt.Sprintf("sleep %g\n", tc.slowCompact.Seconds())
			}
			script += fakeCompactOutput + "IFS= read -r line\n"
			if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("COMPACT_TRANSCRIPT", transcript)
			t.Setenv("COMPACT_WANT", "/compact "+compactInstructions)
			starts := filepath.Join(dir, "starts")
			t.Setenv("COMPACT_STARTS", starts)
			h := &compactHost{fakeHost: &fakeHost{}, snap: settings.Snapshot{}, viewing: map[int]bool{77: tc.viewing}}
			a := New(Config{SessionsDir: sessions, ProjectsDir: projects})
			h.worker = tc.worker
			h.cto = tc.cto
			h.where = settings.Where{Repo: tc.repo}
			if tc.repoThreshold > 0 || tc.agentThreshold > 0 {
				h.snap.Values = append(h.snap.Values,
					settings.Value{Key: "sessions.compaction_threshold_percent", Level: "network", Scope: "network", Value: []byte("80")})
			}
			if tc.repoThreshold > 0 {
				h.snap.Values = append(h.snap.Values,
					settings.Value{Key: "sessions.compaction_threshold_percent", Level: "repo", Scope: tc.repo, Value: []byte(strconv.Itoa(tc.repoThreshold))})
			}
			if tc.agentThreshold > 0 {
				h.snap.Values = append(h.snap.Values,
					settings.Value{Key: "sessions.compaction_threshold_percent", Level: "agent", Scope: "cto", Value: []byte(strconv.Itoa(tc.agentThreshold))})
			}
			a.host = h
			a.compactNow = func() time.Time { return now }
			a.compactBinary = bin
			a.compactPromptTimeout = compactPromptWait
			if tc.noPrompt {
				// This case tests the wait itself, so keep it short.
				a.compactPromptTimeout = 100 * time.Millisecond
			}
			a.compactTimeout = compactWait
			if tc.compactDeadline > 0 {
				// This case tests the deadline itself, so keep it short.
				a.compactTimeout = tc.compactDeadline
			}
			if tc.clients != "" {
				a.compactPS = func(context.Context) ([]byte, error) { return []byte(tc.clients), nil }
			} else {
				a.compactAttached = func(context.Context) (map[string]bool, error) {
					if tc.scanError {
						return nil, fmt.Errorf("process scan failed")
					}
					return map[string]bool{"job-test": tc.attached}, nil
				}
			}
			a.poll()
			a.compactOnce(context.Background())
			if tc.want > 0 || tc.noPrompt {
				now = now.Add(2 * time.Hour)
			} // Still the same idle stretch after another cache lifetime.
			a.poll()
			a.compactOnce(context.Background())
			data, err := os.ReadFile(transcript)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(string(data), `"compact_boundary"`) - 1; got != tc.want {
				t.Fatalf("new boundaries=%d, want %d; logs=%v", got, tc.want, h.logs)
			}
			startBytes, _ := os.ReadFile(starts)
			if tc.noPrompt {
				// The daemon gives up at its prompt deadline, so a slow attach
				// has not written its start marker yet: checking that byte here
				// raced the deadline and failed CI run 49840879480 with
				// "attach attempts=0 want 1". The daemon logs the timeout only
				// after it started the attach, so that line is the signal that
				// it tried exactly once.
				attempts := 0
				for _, l := range h.logs {
					if strings.Contains(l, "attach prompt timeout") {
						attempts++
					}
				}
				if attempts != 1 {
					t.Fatalf("attach attempts=%d want 1; logs=%v", attempts, h.logs)
				}
			} else if wantStarts := max(tc.starts, tc.want); len(startBytes) != wantStarts {
				t.Fatalf("attach attempts=%d want %d", len(startBytes), wantStarts)
			}
			if tc.compactDeadline > 0 {
				// The attach ran and stalled, so the logged error must be the
				// compact deadline, not a failure before the command was typed.
				attempts := 0
				for _, l := range h.logs {
					if strings.Contains(l, "compact boundary: context deadline exceeded") {
						attempts++
					}
				}
				if attempts != 1 {
					t.Fatalf("deadline errors=%d want 1; logs=%v", attempts, h.logs)
				}
			}
			if tc.wantLog != "" {
				n := 0
				for _, l := range h.logs {
					if strings.Contains(l, "event=idle_compact") {
						n++
						if l != tc.wantLog {
							t.Errorf("event line %q, want %q", l, tc.wantLog)
						}
					}
				}
				h.mu.Lock()
				scans := h.scans
				h.mu.Unlock()
				if scans != tc.wantScans {
					t.Errorf("%d herdr scans, want %d", scans, tc.wantScans)
				}
				if n != 1 {
					t.Errorf("%d event lines for one idle stretch, want 1; logs=%v", n, h.logs)
				}
				if tc.want > 0 {
					if got := h.current()[0].LastCompactedAt; got != started.Unix() {
						t.Fatalf("note timestamp=%d", got)
					}
					wantReason := "idle"
					if tc.model != "" {
						fill, _ := protocol.ContextFill(int64(tc.tokens), protocol.ClaudeContextLimit(tc.model))
						wantReason = fmt.Sprintf("fill %d%%", fill)
					}
					if got := h.current()[0].LastCompactedReason; got != wantReason {
						t.Fatalf("note reason=%q, want %q", got, wantReason)
					}
					// The adapter records the finished compaction immediately,
					// not only on the next discovery poll.
					h.mu.Lock()
					notes := append([]compactNote(nil), h.notes...)
					h.mu.Unlock()
					if len(notes) != 1 || notes[0].harness != "claude" || notes[0].session != "test" || notes[0].reason != wantReason || notes[0].at != started.Unix() {
						t.Fatalf("compaction notes=%v, want one %q at %d", notes, wantReason, started.Unix())
					}
					// A real busy observation starts a new stretch; polling idle alone did not.
					// A busy turn writes to the transcript, so write one too: the
					// transcript, not memory, is what survives a restart.
					if f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0600); err != nil {
						t.Fatal(err)
					} else {
						_, err = f.WriteString(fmt.Sprintf("{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"again\"}}\n{\"type\":\"assistant\",\"message\":{\"usage\":{\"input_tokens\":10,\"cache_creation_input_tokens\":20,\"cache_read_input_tokens\":%d}}}\n", tc.tokens-30))
						f.Close()
						if err != nil {
							t.Fatal(err)
						}
					}
					a.mu.Lock()
					f := a.byNative["test"]
					f.info.Status = "busy"
					a.byNative["test"] = f
					a.observeCompactStateLocked(f.info)
					f.info.Status = tc.status
					f.info.LastActive = old.Unix()
					a.byNative["test"] = f
					a.mu.Unlock()
					a.compactOnce(context.Background())
					data, _ = os.ReadFile(transcript)
					if strings.Count(string(data), `"compact_boundary"`) != 3 {
						t.Fatalf("next idle stretch did not compact: %s logs=%v", data, h.logs)
					}
				}
			}
		})
	}
}

// The shipped Anthropic window is an hour, and the idle trigger keeps a
// margin, so a Claude session compacts between 50 and 59 minutes idle: the
// same place it did when the rule was a fixed 50 minutes.
func TestIdleCompactClaudeCacheWindow(t *testing.T) {
	windows := settings.Snapshot{}.Map("sessions.cache_window_seconds", settings.Where{})
	if got := windows["anthropic"]; got != 3600 {
		t.Fatalf("anthropic window=%d, want 3600", got)
	}
	idle := protocol.CacheIdleAfter(windows, "anthropic")
	if idle < 50*time.Minute || idle > 59*time.Minute {
		t.Fatalf("Claude idle compaction after %v, want 50 to 59 minutes", idle)
	}
	if got := protocol.CacheIdleAfter(windows, "fake"); got != 270*time.Second {
		t.Fatalf("default window idle after %v, want 4m30s", got)
	}
}

type compactHost struct {
	*fakeHost
	snap    settings.Snapshot
	viewing map[int]bool
	worker  bool
	cto     bool
	where   settings.Where
	scans   int // calls of AttachClientsViewing: one per scan
	notes   []compactNote
	typed   []string // texts the adapter told the host it typed
}

// compactNote is one record the adapter sent with NoteCompacted.
type compactNote struct {
	harness, session string
	at               int64
	reason           string
}

func (h *compactHost) SettingsWhere(harness, nativeID string) settings.Where {
	if harness == "claude" && nativeID == "test" {
		return h.where
	}
	return settings.Where{}
}

func (h *compactHost) IsWorkerSession(harness, nativeID string) bool {
	return h.worker && harness == "claude" && nativeID == "test"
}

// IsClaudeCTOJob makes the fake job "job-test" the CTO's conversation.
func (h *compactHost) IsClaudeCTOJob(job string) bool {
	return h.cto && job == "job-test"
}

func (h *compactHost) NoteCompacted(harness, nativeID string, at int64, reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.notes = append(h.notes, compactNote{harness: harness, session: nativeID, at: at, reason: reason})
}

func (h *compactHost) NoteTypedPrompt(harness, nativeID, text string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.typed = append(h.typed, harness+" "+nativeID+" "+text)
}

func (h *compactHost) AttachClientsViewing(pids []int) map[int]bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.scans++
	out := map[int]bool{}
	for _, pid := range pids {
		out[pid] = h.viewing[pid]
	}
	return out
}

func (h *compactHost) SettingsSnapshot() settings.Snapshot { return h.snap }

// A fresh daemon (an empty compactStates) must read the "already compacted,
// nothing since" answer from the transcript, so a restart does not compact a
// session that has had no turn since its last compaction. These transcripts are
// synthetic copies of the shapes Claude Code writes (type=system
// subtype=compact_boundary, then a type=user entry with isCompactSummary).
func TestIdleCompactNoActivitySinceCompact(t *testing.T) {
	testpty.Skip(t)
	const (
		assistant   = `{"type":"assistant","message":{"usage":{"input_tokens":10,"cache_creation_input_tokens":20,"cache_read_input_tokens":299970}}}` + "\n"
		boundary    = `{"type":"system","subtype":"compact_boundary","compactMetadata":{"trigger":"manual","preTokens":300000,"postTokens":20000}}` + "\n"
		summary     = `{"type":"user","isCompactSummary":true,"message":{"role":"user","content":"This session is being continued from a previous conversation."}}` + "\n"
		attachment  = `{"type":"attachment","attachment":{"type":"file"}}` + "\n"
		bookkeeping = `{"type":"last-prompt","lastPrompt":"older prompt"}` + "\n"
		// The exact entries a real /compact writes after the boundary and the
		// summary (checked against transcripts on this machine, read-only).
		compactCommand = summary +
			`{"type":"user","isMeta":true,"message":{"role":"user","content":"<local-command-caveat>The command below was run directly in Claude Code, not sent to you as a message.</local-command-caveat>"}}` + "\n" +
			`{"type":"user","message":{"role":"user","content":"<command-name>/compact</command-name>             <command-message>compact</command-message>             <command-args></command-args>"}}` + "\n" +
			`{"type":"user","message":{"role":"user","content":"<local-command-stdout>\u001b[2mCompacted (ctrl+o to see full summary)\u001b[22m</local-command-stdout>"}}` + "\n"
		newTurn = `{"type":"user","message":{"role":"user","content":"a new question"}}` + "\n" + assistant
	)
	skip := "event=idle_compact session=test result=skipped:no_activity_since_compact"
	for _, tc := range []struct {
		name       string
		body       string
		wantLog    string
		want       int   // new boundaries written by the fake claude
		wantTokens int64 // contextTokens before compaction
	}{
		{name: "transcript ends at the compact summary", body: assistant + boundary + summary, wantLog: skip, wantTokens: 20000},
		{name: "transcript ends at the compact boundary", body: assistant + boundary, wantLog: skip, wantTokens: 20000},
		{name: "bookkeeping after the compaction is not a turn", body: assistant + boundary + summary + attachment + bookkeeping, wantLog: skip, wantTokens: 20000},
		{name: "the command entries of a daemon /compact are not a turn", body: assistant + boundary + compactCommand + attachment, wantLog: skip, wantTokens: 20000},
		{name: "a turn after the compaction compacts again", body: assistant + boundary + summary + newTurn, wantLog: "event=idle_compact session=test result=ok", want: 1, wantTokens: 300000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			sessions := filepath.Join(dir, "sessions")
			t.Setenv("AGENT_NET_CLAUDE_SESSIONS_DIR", sessions)
			projects := filepath.Join(dir, "projects")
			td := filepath.Join(projects, transcriptDir(dir))
			if err := os.MkdirAll(sessions, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(td, 0700); err != nil {
				t.Fatal(err)
			}
			transcript := filepath.Join(td, "test.jsonl")
			if err := os.WriteFile(transcript, []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			sf := filepath.Join(sessions, fmt.Sprintf("%d.json", os.Getpid()))
			if err := os.WriteFile(sf, []byte(fmt.Sprintf(`{"pid":%d,"sessionId":"test","cwd":%q,"kind":"bg","jobId":"job-test","status":"idle"}`, os.Getpid(), dir)), 0600); err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-2 * time.Hour)
			for _, p := range []string{sf, transcript} {
				if err := os.Chtimes(p, old, old); err != nil {
					t.Fatal(err)
				}
			}
			bin := filepath.Join(dir, "claude")
			script := "#!/bin/sh\nstty -echo\nprintf x >> \"$COMPACT_STARTS\"\nprintf '❯'\nIFS= read -r line\n[ \"$1\" = attach ] && [ \"$2\" = job-test ] && [ \"$line\" = \"$COMPACT_WANT\" ] || exit 12\n" + fakeCompactOutput + "IFS= read -r line\n"
			if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("COMPACT_TRANSCRIPT", transcript)
			t.Setenv("COMPACT_WANT", "/compact "+compactInstructions)
			starts := filepath.Join(dir, "starts")
			t.Setenv("COMPACT_STARTS", starts)
			// The fixture's 300000 tokens are above the fixed 200000 threshold, so
			// only the activity check decides here.
			h := &compactHost{fakeHost: &fakeHost{}, snap: settings.Snapshot{}}
			a := New(Config{SessionsDir: sessions, ProjectsDir: projects}) // empty compactStates: a fresh daemon
			a.host = h
			a.compactBinary = bin
			a.compactPromptTimeout = compactPromptWait
			a.compactTimeout = compactWait
			a.compactAttached = func(context.Context) (map[string]bool, error) { return map[string]bool{}, nil }
			if got := contextTokens(transcript); got != tc.wantTokens {
				t.Fatalf("contextTokens=%d, want %d", got, tc.wantTokens)
			}
			a.poll()
			a.compactOnce(context.Background())
			data, err := os.ReadFile(transcript)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(string(data), `"compact_boundary"`) - strings.Count(tc.body, `"compact_boundary"`); got != tc.want {
				t.Fatalf("new boundaries=%d, want %d; logs=%v", got, tc.want, h.logs)
			}
			startBytes, _ := os.ReadFile(starts)
			if len(startBytes) != tc.want {
				t.Fatalf("attach attempts=%d, want %d", len(startBytes), tc.want)
			}
			found := false
			for _, l := range h.logs {
				if strings.Contains(l, tc.wantLog) {
					found = true
				}
			}
			if !found {
				t.Fatalf("missing log %q; logs=%v", tc.wantLog, h.logs)
			}
		})
	}
}

// The daemon types "/compact " and the fixed instructions as keys, with no
// bracketed paste, then a carriage return, into the attach terminal. With the
// paste markers the CTO got "\/compact" and the command did not run. The fake
// claude reads the raw bytes (raw mode keeps the \r) and checks them byte for
// byte.
func TestIdleCompactTypesFixedInstructions(t *testing.T) {
	testpty.Skip(t)
	const assistant = `{"type":"assistant","message":{"usage":{"input_tokens":10,"cache_creation_input_tokens":20,"cache_read_input_tokens":299970}}}` + "\n"
	dir := t.TempDir()
	sessions := filepath.Join(dir, "sessions")
	t.Setenv("AGENT_NET_CLAUDE_SESSIONS_DIR", sessions)
	projects := filepath.Join(dir, "projects")
	td := filepath.Join(projects, transcriptDir(dir))
	if err := os.MkdirAll(sessions, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(td, 0700); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(td, "test.jsonl")
	if err := os.WriteFile(transcript, []byte(assistant), 0600); err != nil {
		t.Fatal(err)
	}
	sf := filepath.Join(sessions, fmt.Sprintf("%d.json", os.Getpid()))
	if err := os.WriteFile(sf, []byte(fmt.Sprintf(`{"pid":%d,"sessionId":"test","cwd":%q,"kind":"bg","jobId":"job-test","status":"idle"}`, os.Getpid(), dir)), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	for _, p := range []string{sf, transcript} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	want := "/compact " + compactInstructions + "\r"
	bin := filepath.Join(dir, "claude")
	script := fmt.Sprintf("#!/bin/sh\nstty raw -echo\nprintf '❯'\ndd bs=1 count=%d of=\"$COMPACT_LINE\" 2>/dev/null\n", len(want)) + fakeCompactOutput + "IFS= read -r line\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COMPACT_TRANSCRIPT", transcript)
	line := filepath.Join(dir, "typed")
	t.Setenv("COMPACT_LINE", line)
	h := &compactHost{fakeHost: &fakeHost{}, snap: settings.Snapshot{}}
	a := New(Config{SessionsDir: sessions, ProjectsDir: projects})
	a.host = h
	a.compactBinary = bin
	a.compactPromptTimeout = compactPromptWait
	a.compactTimeout = compactWait
	a.compactAttached = func(context.Context) (map[string]bool, error) { return map[string]bool{}, nil }
	a.poll()
	a.compactOnce(context.Background())
	got, err := os.ReadFile(line)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("typed %q, want %q; logs=%v", got, want, h.logs)
	}
	// The daemon must know the line is its own, not the owner's.
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.typed) != 1 || h.typed[0] != "claude test /compact "+compactInstructions {
		t.Fatalf("host was told %q", h.typed)
	}
}
