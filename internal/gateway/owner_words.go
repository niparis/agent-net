package gateway

import (
	"database/sql"
	"strings"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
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
	at    int64
	text  string
	exact bool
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
// not kept, and keeping new ones drops the expired entries. exact is as in
// protocol.OwnerWordsKeep.
func (s *Store) KeepOwnerWords(session, text string, at time.Time, exact bool) error {
	text = strings.TrimSpace(text)
	if session == "" || text == "" || protocol.InjectedClaudePrompt(text) {
		return nil
	}
	if len(text) > protocol.MaxOwnerWordsBytes {
		text = strings.ToValidUTF8(text[:protocol.MaxOwnerWordsBytes], "")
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
		if e.text == text && e.exact == exact {
			list[i].at = max(e.at, at.UnixNano())
			return nil
		}
	}
	list = append(list, ownerWordsEntry{at: at.UnixNano(), text: text, exact: exact})
	if len(list) > protocol.MaxOwnerWordsPerSession {
		list = append([]ownerWordsEntry(nil), list[len(list)-protocol.MaxOwnerWordsPerSession:]...)
	}
	o.by[session] = list
	return nil
}

// FindOwnerWords finds the quote in what the owner typed in any session, or in
// a message he sent in person, in the last window, ignoring case and white
// space. It names the latest one that holds it, by the session he typed in or
// sent to, and never returns the text.
func (s *Store) FindOwnerWords(quote string) (protocol.OwnerWordsFound, error) {
	since := s.now().Add(-protocol.OwnerWordsWindow).UnixNano()
	best := s.findKeptOwnerWords(quote, since)
	fromMessage, err := s.findOwnerMessageWords(quote, since)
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
			if e.at > best.At && protocol.OwnerRecordMatch(quote, e.text, e.exact) {
				best = protocol.OwnerWordsFound{Found: true, Session: session, At: e.at}
			}
		}
	}
	return best
}

// findOwnerMessageWords looks in the stored messages the owner sent in the
// window. The sender's harness comes from the session record, never from the
// message body, so only a send as the owner counts. Some of those are not words
// the owner typed: a worker's brief, a notice (both kinds of agent-net text),
// and his overrule or let stand of an agent's answer, which repeats the agent's
// request.
func (s *Store) findOwnerMessageWords(quote string, since int64) (protocol.OwnerWordsFound, error) {
	owners, err := s.ownerSessionIDs()
	if err != nil {
		return protocol.OwnerWordsFound{}, err
	}
	var best protocol.OwnerWordsFound
	for _, owner := range owners {
		rows, err := s.db.Query(`SELECT recipient, type, parent_id, body, worker_task, created_at FROM messages m
			WHERE sender=? AND created_at>=? AND state<>? AND type<>? AND idem_key NOT LIKE ?
			AND NOT EXISTS (SELECT 1 FROM graph_outcomes go WHERE go.overrule_message_id=m.id)`,
			owner, since, protocol.StateWithdrawn, protocol.TypeNotification, ownerItemKeyPrefix+"%")
		if err != nil {
			return best, err
		}
		for rows.Next() {
			var m protocol.Message
			var workerTask sql.NullBool
			var at int64
			if err := rows.Scan(&m.To, &m.Type, &m.ParentID, &m.Body, &workerTask, &at); err != nil {
				rows.Close()
				return best, err
			}
			if workerTask.Valid {
				m.WorkerTask = &workerTask.Bool
			}
			if at <= best.At || protocol.IsWorkerTask(m) {
				continue
			}
			// The same trimming as a prompt he typed: a pasted block, or a
			// block a harness injected, is not his own words.
			text := strings.Join(protocol.OwnerTypedSegments(m.Body), protocol.OwnerTypedSeparator)
			if protocol.OwnerWordsMatch(quote, []string{text}) {
				best = protocol.OwnerWordsFound{Found: true, Session: m.To, At: at, Source: protocol.OwnerWordsSourceMessage}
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
