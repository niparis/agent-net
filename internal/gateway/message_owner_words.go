package gateway

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/niparis/agent-net/internal/protocol"
)

type messageOwnerSource struct {
	text    string
	at      int64
	message bool
}

// messageOwnerWords never searches a different session's prompts or messages.
func (s *Store) messageOwnerWords(session, quote string) (messageOwnerSource, error) {
	since := s.now().Add(-protocol.OwnerWordsWindow).UnixNano()
	var best messageOwnerSource
	o := &s.ownerWords
	o.mu.Lock()
	for _, e := range o.by[session] {
		if e.at >= since && e.at > best.at && protocol.OwnerRecordMatch(quote, e.text, e.exact) {
			best = messageOwnerSource{text: e.text, at: e.at}
		}
	}
	o.mu.Unlock()
	rows, err := s.db.Query(`SELECT m.body,m.type,m.parent_id,m.worker_task,m.created_at FROM messages m JOIN sessions s ON s.id=m.sender
		WHERE s.harness=? AND m.recipient=? AND m.created_at>=? AND m.state<>? AND m.type<>? AND m.idem_key NOT LIKE ?
		AND NOT EXISTS (SELECT 1 FROM graph_outcomes go WHERE go.overrule_message_id=m.id)`, protocol.OwnerHarness, session, since, protocol.StateWithdrawn, protocol.TypeNotification, ownerItemKeyPrefix+"%")
	if err != nil {
		return best, err
	}
	defer rows.Close()
	for rows.Next() {
		var m protocol.Message
		var workerTask sql.NullBool
		var at int64
		if err := rows.Scan(&m.Body, &m.Type, &m.ParentID, &workerTask, &at); err != nil {
			return best, err
		}
		if workerTask.Valid {
			m.WorkerTask = &workerTask.Bool
		}
		if at <= best.at || protocol.IsWorkerTask(m) {
			continue
		}
		text := strings.Join(protocol.OwnerTypedSegments(m.Body), protocol.OwnerTypedSeparator)
		if protocol.OwnerWordsMatch(quote, []string{text}) {
			best = messageOwnerSource{text: text, at: at, message: true}
		}
	}
	return best, rows.Err()
}

// ownerWordsExcerpt keeps the context around the matching text, including any
// nearby negation. The index maps folded words back to the original runes.
func ownerWordsExcerpt(text, quote string) string {
	text = strings.ReplaceAll(text, protocol.OwnerTypedSeparator, " ... ")
	r := []rune(text)
	var folded []rune
	var offsets []int
	space := false
	for i, c := range r {
		if unicode.IsSpace(c) {
			space = len(folded) > 0
			continue
		}
		if space {
			folded = append(folded, ' ')
			offsets = append(offsets, i)
			space = false
		}
		folded = append(folded, unicode.ToLower(c))
		offsets = append(offsets, i)
	}
	q := []rune(protocol.NormalizeOwnerWords(quote))
	start := 0
	for i := 0; i+len(q) <= len(folded); i++ {
		if string(folded[i:i+len(q)]) == string(q) {
			start = offsets[i]
			break
		}
	}
	const limit = 500
	from := max(0, start-(limit-len(q))/2)
	to := min(len(r), from+limit)
	from = max(0, to-limit)
	out := string(r[from:to])
	if from > 0 {
		out = "..." + out
	}
	if to < len(r) {
		out += "..."
	}
	return cleanOwnerNote(out)
}

func cleanOwnerNote(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	return protocol.NeutralizeMarkers(strings.Join(strings.Fields(s), " "))
}

func (s *Store) messageOwnerNote(session, quote string) (string, error) {
	if !protocol.OwnerWordsQuoteFits(quote) {
		return "", reject(protocol.MessageOwnerWordsNotFound)
	}
	src, err := s.messageOwnerWords(session, quote)
	if err != nil {
		return "", err
	}
	if src.at == 0 {
		return "", reject(protocol.MessageOwnerWordsNotFound)
	}
	name := cleanOwnerNote(sessionLabel(s.db, session))
	verb := "typed in"
	if src.message {
		verb = "sent to"
	}
	return fmt.Sprintf("your user %s %s at %s: %q", verb, name, time.Unix(0, src.at).UTC().Format("2006-01-02 15:04 UTC"), ownerWordsExcerpt(src.text, quote)), nil
}
