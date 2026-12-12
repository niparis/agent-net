package gateway

import (
	"database/sql"
	"strings"
	"time"
	"unicode"

	"github.com/niparis/agent-net/internal/protocol"
)

// RememberOwnerPrompt keeps only the latest prompt of a session; it is never
// logged. The daemon sends the owner's typed text with pasted blocks already
// removed, so the cut below can lose his last words but cannot keep pasted
// ones.
func (s *Store) RememberOwnerPrompt(session, prompt string) error {
	// Claude delivers peer messages, task notices and reminders as user turns.
	// They are not the owner's words, so they are not kept. The owner's earlier
	// prompt stays: a message that lands between the owner's prompt and the
	// agent's send must not erase what the owner asked.
	if protocol.InjectedClaudePrompt(prompt) {
		return nil
	}
	r := []rune(prompt)
	if len(r) > 300 {
		prompt = string(r[:300])
	}
	_, err := s.db.Exec(`UPDATE sessions SET owner_prompt=?, owner_prompt_at=? WHERE id=?`, prompt, s.now().UnixNano(), session)
	return err
}

func mentionsName(text, name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return false
	}
	text = strings.ToLower(text)
	for offset := 0; offset < len(text); {
		i := strings.Index(text[offset:], name)
		if i < 0 {
			return false
		}
		i += offset
		end := i + len(name)
		boundary := func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' }
		before := []rune(text[:i])
		after := []rune(text[end:])
		if (len(before) == 0 || boundary(before[len(before)-1])) && (len(after) == 0 || boundary(after[0])) {
			return true
		}
		offset = end
	}
	return false
}

// signalRequest keeps the owner's prompt on the first request its session
// sends after the prompt, when the prompt names the recipient, its project or
// its name. The prompt explains at most that first send, so it is cleared
// either way.
func (s *Store) signalRequest(tx *sql.Tx, m protocol.Message) error {
	var prompt, from, to, name string
	var at int64
	err := tx.QueryRow(`SELECT a.owner_prompt,a.owner_prompt_at,COALESCE(NULLIF(a.repo_project,''),a.announced_project),COALESCE(NULLIF(b.repo_project,''),b.announced_project),b.name FROM sessions a JOIN sessions b ON b.id=? WHERE a.id=?`, m.To, m.From).Scan(&prompt, &at, &from, &to, &name)
	if err == sql.ErrNoRows || (err == nil && prompt == "") {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE sessions SET owner_prompt='', owner_prompt_at=0 WHERE id=?`, m.From); err != nil {
		return err
	}
	if m.CreatedAt.UnixNano()-at < 0 || m.CreatedAt.UnixNano()-at > int64(10*time.Minute) {
		return nil
	}
	if !mentionsName(prompt, to) && !mentionsName(prompt, name) {
		return nil
	}
	_, err = tx.Exec(`UPDATE messages SET owner_prompt=? WHERE id=?`, prompt, m.ID)
	return err
}
