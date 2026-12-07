package gateway

import (
	"strings"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// maxOwnerWordsPerSession and maxOwnerWordsBytes bound the store, the same
// bounds a machine keeps in memory.
const (
	maxOwnerWordsPerSession = 20
	maxOwnerWordsBytes      = 16 * 1024
)

// ownerWords keeps what the owner typed in each session for
// protocol.OwnerWordsWindow, so a worker start's owner_words quote counts
// whichever session or machine he typed it in. It lives in memory only: his
// words are never written to gateway.db, so no backup copies them. A restart
// forgets them, and each machine sends its own again when it reconnects. mu
// is a leaf lock, never held across a call.
type ownerWords struct {
	mu sync.Mutex
	by map[string][]ownerWordsEntry
}

type ownerWordsEntry struct {
	at   int64
	text string
}

// dropExpired removes the entries older than since. Callers hold mu.
func (o *ownerWords) dropExpired(since int64) {
	for session, list := range o.by {
		kept := list[:0]
		for _, e := range list {
			if e.at >= since {
				kept = append(kept, e)
			}
		}
		if len(kept) == 0 {
			delete(o.by, session)
		} else {
			o.by[session] = kept
		}
	}
}

// KeepOwnerWords keeps a prompt the owner typed in a session. The machine has
// already removed pasted blocks and the turns a harness injects; an injected
// turn that still reaches here is dropped. Words older than the window are
// not kept, and keeping new ones drops the expired entries.
func (s *Store) KeepOwnerWords(session, text string, at time.Time) error {
	text = strings.TrimSpace(text)
	if session == "" || text == "" || protocol.InjectedClaudePrompt(text) {
		return nil
	}
	if len(text) > maxOwnerWordsBytes {
		text = strings.ToValidUTF8(text[:maxOwnerWordsBytes], "")
	}
	now := s.now()
	if at.IsZero() || at.After(now) {
		at = now
	}
	since := now.Add(-protocol.OwnerWordsWindow).UnixNano()
	if at.UnixNano() < since {
		return nil
	}
	o := &s.ownerWords
	o.mu.Lock()
	defer o.mu.Unlock()
	o.dropExpired(since)
	if o.by == nil {
		o.by = map[string][]ownerWordsEntry{}
	}
	list := o.by[session]
	// A machine sends its words again when it reconnects: a prompt is kept
	// once, at its latest time.
	for i, e := range list {
		if e.text == text {
			list[i].at = max(e.at, at.UnixNano())
			return nil
		}
	}
	list = append(list, ownerWordsEntry{at: at.UnixNano(), text: text})
	if len(list) > maxOwnerWordsPerSession {
		list = append([]ownerWordsEntry(nil), list[len(list)-maxOwnerWordsPerSession:]...)
	}
	o.by[session] = list
	return nil
}

// FindOwnerWords finds the quote in what the owner typed in any session in
// the last window, ignoring case and white space. It names the latest prompt
// that holds it, and never returns the text.
func (s *Store) FindOwnerWords(quote string) (protocol.OwnerWordsFound, error) {
	return s.FindOwnerWordsFor(quote, "")
}

// FindOwnerWordsFor is FindOwnerWords, and also looks in the messages the
// owner sent in person to caller. Only the session he sent a message to may
// quote it. A message from any other sender does not count, whatever its body
// says. The returned session is the prompt's, or the caller's for a message.
func (s *Store) FindOwnerWordsFor(quote, caller string) (protocol.OwnerWordsFound, error) {
	since := s.now().Add(-protocol.OwnerWordsWindow).UnixNano()
	best := s.findKeptOwnerWords(quote, since)
	if caller == "" {
		return best, nil
	}
	fromMessage, err := s.findOwnerMessageWords(quote, caller, since)
	if err != nil {
		return best, err
	}
	if fromMessage.Found && fromMessage.At > best.At {
		return fromMessage, nil
	}
	return best, nil
}

// findKeptOwnerWords is the in-memory store of prompts, for the window that
// starts at since.
func (s *Store) findKeptOwnerWords(quote string, since int64) protocol.OwnerWordsFound {
	o := &s.ownerWords
	o.mu.Lock()
	defer o.mu.Unlock()
	o.dropExpired(since)
	var best protocol.OwnerWordsFound
	for session, list := range o.by {
		for _, e := range list {
			if e.at > best.At && protocol.OwnerWordsMatch(quote, []string{e.text}) {
				best = protocol.OwnerWordsFound{Found: true, Session: session, At: e.at}
			}
		}
	}
	return best
}

// findOwnerMessageWords looks in the stored messages the owner sent to caller
// in the window. The sender's harness comes from the session record, never
// from the message body, so only the owner's in-person send counts.
func (s *Store) findOwnerMessageWords(quote, caller string, since int64) (protocol.OwnerWordsFound, error) {
	owners, err := s.ownerSessionIDs()
	if err != nil {
		return protocol.OwnerWordsFound{}, err
	}
	var best protocol.OwnerWordsFound
	for _, owner := range owners {
		rows, err := s.db.Query(`SELECT body, created_at FROM messages
			WHERE sender=? AND recipient=? AND created_at>=? AND state<>?`,
			owner, caller, since, protocol.StateWithdrawn)
		if err != nil {
			return best, err
		}
		for rows.Next() {
			var body string
			var at int64
			if err := rows.Scan(&body, &at); err != nil {
				rows.Close()
				return best, err
			}
			// The same trimming as a prompt he typed: a pasted block, or a
			// block a harness injected, is not his own words.
			text := strings.Join(protocol.OwnerTypedSegments(body), protocol.OwnerTypedSeparator)
			if at > best.At && protocol.OwnerWordsMatch(quote, []string{text}) {
				best = protocol.OwnerWordsFound{Found: true, Session: caller, At: at, Source: protocol.OwnerWordsSourceMessage}
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return best, err
		}
	}
	return best, nil
}

// ownerSessionIDs lists the owner pseudo-sessions of every machine. There is
// one per machine, so this stays a short list.
func (s *Store) ownerSessionIDs() ([]string, error) {
	rows, err := s.db.Query(`SELECT id FROM sessions WHERE harness=?`, protocol.OwnerHarness)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// RecordOwnerTyped notes that the owner typed in a session. Viewing or
// attaching does not call it.
func (s *Store) RecordOwnerTyped(session string) error {
	_, err := s.db.Exec(`UPDATE sessions SET owner_typed_at=? WHERE id=?`, s.now().UnixNano(), session)
	return err
}
