package gateway

import (
	"database/sql"
	"strings"
	"time"
	"unicode"

	"github.com/niparis/agent-net/internal/protocol"
)

// blockedPhrases are the words, anywhere in an announce, that say the session
// waits for someone. The idle check's answer "blocked ..." at the start of an
// announce counts too (parseCheckAnswer).
var blockedPhrases = []string{"blocked on", "waiting on"}

// notBlockedBefore are the words that turn a phrase around: "not blocked on
// anything", "no longer waiting on the owner", "was blocked on CI".
var notBlockedBefore = []string{"not", "no", "no longer", "never", "was", "were", "isn't", "wasn't", "aren't"}

// taskReadsBlocked tells whether the text of an announce says its session is
// blocked or waiting. An announce that starts with "done" never does.
func taskReadsBlocked(task string) bool {
	task = strings.TrimSpace(task)
	kind, _ := parseCheckAnswer(task)
	switch kind {
	case "blocked":
		return true
	case "done":
		return false
	}
	lower := strings.ToLower(task)
	for _, phrase := range blockedPhrases {
		for from := 0; from < len(lower); {
			i := strings.Index(lower[from:], phrase)
			if i < 0 {
				break
			}
			i += from
			from = i + len(phrase)
			if phraseStandsAlone(lower, i, from) {
				return true
			}
		}
	}
	return false
}

// phraseStandsAlone checks that the phrase at lower[start:end] is a whole
// phrase ("unblocked on" is not) and is not turned around by a word before it.
func phraseStandsAlone(lower string, start, end int) bool {
	if start > 0 {
		if r := []rune(lower[:start]); unicode.IsLetter(r[len(r)-1]) || unicode.IsDigit(r[len(r)-1]) {
			return false
		}
	}
	if end < len(lower) {
		if r := []rune(lower[end:])[0]; unicode.IsLetter(r) || unicode.IsDigit(r) {
			return false
		}
	}
	before := strings.TrimRight(lower[:start], " \t,;:-(")
	for _, w := range notBlockedBefore {
		if before == w || strings.HasSuffix(before, " "+w) {
			return false
		}
	}
	return true
}

// blockedReading is what an announce says when it reads as blocked or waiting:
// the task, plus the text of the wait the announce set. ok is false when it
// reads as neither.
func blockedReading(task string, waiting *protocol.Waiting) (text string, ok bool) {
	task = strings.TrimSpace(task)
	w := protocol.CleanWaiting(waiting)
	if w == nil && !taskReadsBlocked(task) {
		return "", false
	}
	text = task
	if w != nil && w.Text != "" && !strings.Contains(task, w.Text) {
		if text != "" {
			text += " "
		}
		text += "(waiting: " + w.Text + ")"
	}
	return text, text != ""
}

// memberLabel is how a notice and a loop tick name a member session: its agent,
// then its own name. The id follows in a notice, so the lead can message it.
func memberLabel(q interface{ QueryRow(string, ...any) *sql.Row }, session string) string {
	var agent, name string
	if q.QueryRow(`SELECT COALESCE((SELECT display_name FROM agents WHERE id=s.agent_id),''),COALESCE(s.name,'')
		FROM sessions s WHERE s.id=?`, session).Scan(&agent, &name) != nil {
		return session
	}
	return firstNonEmpty(agent, name, session)
}

func clockText(unixNano int64, now time.Time) string {
	t := time.Unix(0, unixNano).UTC()
	if t.Format("2006-01-02") == now.UTC().Format("2006-01-02") {
		return t.Format("15:04") + " UTC"
	}
	return t.Format("2006-01-02 15:04") + " UTC"
}

// blockedKey is the fingerprint of a blocked or waiting reading. A wait that
// has a text is told once for that text, whatever task line stands around it:
// a session that rewords its task while it waits has not changed what it
// waits for. Without a wait, the whole reading counts.
func blockedKey(text string, w *protocol.Waiting) string {
	if w != nil && strings.TrimSpace(w.Text) != "" {
		return checkTaskHash("wait: " + w.Text)
	}
	return checkTaskHash(text)
}
