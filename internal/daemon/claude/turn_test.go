package claude

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const refusedText = "There's an issue with the selected model (claude-opus-5-6:high). It may not exist or you may not have access to it. Run /model to pick a different model."

func refusedLine(at, code string) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"error":%q,"isApiErrorMessage":true,"message":{"role":"assistant","model":"<synthetic>","content":[{"type":"text","text":%q}]}}`, at, code, refusedText)
}

// The adapter reports the newest answered turn: the API error with its time,
// whether the model was refused, and whether the model ever answered before.
func TestAdapterReportsHowTheNewestTurnWent(t *testing.T) {
	const at = "2026-12-30T10:00:00Z"
	user := `{"type":"user","message":{"role":"user","content":"hello"}}`
	side := `{"type":"assistant","isSidechain":true,"message":{"role":"assistant","model":"claude-haiku-5-5","content":[]}}`
	placeholder := `{"type":"assistant","isApiErrorMessage":false,"message":{"role":"assistant","model":"<synthetic>","content":[{"type":"text","text":"No response requested."}]}}`
	for _, tc := range []struct {
		name                  string
		lines                 []string
		reported              bool
		errText               string
		modelRefused, isFirst bool
	}{
		{"no answer yet", []string{user}, false, "", false, false},
		{"first turn refused", []string{user, refusedLine(at, "model_not_found")}, true, refusedText, true, true},
		{"refused by its text", []string{user, refusedLine(at, "unknown")}, true, refusedText, true, true},
		{"sub-agent and placeholder are no answer", []string{side, placeholder, refusedLine(at, "model_not_found"), user}, true, refusedText, true, true},
		{"later turn refused", []string{user, assistant("claude-opus-5-5", ""), user, refusedLine(at, "model_not_found")}, true, refusedText, true, false},
		{"other error", []string{user, apiError(at, "API Error: Connection lost")}, true, "API Error: Connection lost", false, true},
		{"answered after an error", []string{refusedLine(at, "model_not_found"), assistant("claude-opus-5-5", "")}, true, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			writeLines(t, filepath.Join(filepath.Dir(r.sessions), "projects", transcriptDir("/work/x"), "sess-t.jsonl"), tc.lines...)
			body := fmt.Sprintf(`{"pid":%d,"sessionId":"sess-t","cwd":"/work/x","status":"idle","kind":"bg","messagingSocketPath":%q}`, os.Getpid(), r.inboxPath)
			if err := os.WriteFile(filepath.Join(r.sessions, fmt.Sprintf("%d.json", os.Getpid())), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			eventually(t, "the session is seen", func() bool {
				c := r.host.current()
				return len(c) == 1 && c[0].NativeID == "sess-t"
			})
			if !tc.reported {
				time.Sleep(50 * time.Millisecond)
				if got, ok := r.host.turn("sess-t"); ok {
					t.Fatalf("reported %+v for a session with no answer", got)
				}
				return
			}
			eventually(t, "the turn is reported", func() bool { _, ok := r.host.turn("sess-t"); return ok })
			got, _ := r.host.turn("sess-t")
			if got.Error != tc.errText || got.ModelRefused != tc.modelRefused || got.First != tc.isFirst {
				t.Fatalf("turn = %+v", got)
			}
			if want, _ := time.Parse(time.RFC3339, at); tc.errText != "" && !got.At.Equal(want) {
				t.Fatalf("error time = %v, want %v", got.At, want)
			}
		})
	}
}
