package gateway

import (
	"database/sql"
	"errors"

	"github.com/niparis/agent-net/internal/protocol"
)

// citedNotes builds the notes for the messages that m's body cites by ID
// (decision 0121). A cited message gets a note only when the sender of m was
// its sender or its recipient. For any other ID nothing is added, so an
// unrelated session learns nothing, not even that the ID exists.
func (s *Store) citedNotes(m protocol.Message) ([]string, error) {
	// Batch bodies already include the originals in full. Keep external
	// citations, but do not quote the batch's own contents a second time.
	included := map[string]bool{m.ID: true}
	var include func([]protocol.Message)
	include = func(messages []protocol.Message) {
		for _, message := range messages {
			included[message.ID] = true
			include(message.Batch)
		}
	}
	include(m.Batch)
	var notes []string
	for _, id := range protocol.CitedIDs(m.Body) {
		if included[id] {
			continue
		}
		cited, ok, err := s.Message(id)
		if err != nil {
			return nil, err
		}
		if !ok || (cited.From != m.From && cited.To != m.From) {
			continue
		}
		toName, err := s.sessionDisplayName(cited.To)
		if err != nil {
			return nil, err
		}
		if m.To == cited.From || m.To == cited.To {
			notes = append(notes, protocol.CitedHeader(cited, cited.FromName, toName))
		} else {
			notes = append(notes, protocol.CitedNote(cited, cited.FromName, toName))
		}
	}
	return notes, nil
}

// sessionDisplayName is the profile name, else the session name, else the title.
func (s *Store) sessionDisplayName(id string) (string, error) {
	var name, title string
	err := s.db.QueryRow(`SELECT COALESCE(s.name,''), COALESCE(s.title,'')
		FROM sessions s WHERE s.id=?`, id).Scan(&name, &title)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	if name == "" {
		name = title
	}
	return name, nil
}
