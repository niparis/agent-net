package gateway

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// Authority (decision 0089, 0205). The sender of a message may mark it as an
// order only when it is the recipient's lead in the Sessions tree. agent-net checks the tree on every send and writes
// the label on every delivery; a sender cannot write a label in the body.

// orderAbove says whether the sender is the recipient's lead in the Sessions
// tree (decision 0205) and, if so, fills in what the order note needs.
func orderAbove(q leadDB, sender, recipient string, now time.Time) (protocol.OrderInfo, bool, error) {
	var none protocol.OrderInfo
	i, _, err := sessionLeadInfoQ(q, recipient)
	if err != nil || i.lead == "" {
		return none, false, err
	}
	// A member's worker sits under the repo lead, but the member that started
	// it still gives it orders.
	if i.lead != sender && (i.worker == "" || i.worker != sender) {
		return none, false, nil
	}
	return protocol.OrderInfo{Lead: sessionLabel(q, sender), Above: "the owner", Name: i.repoName}, true, nil
}

// checkOrderFlag runs in the send transaction. It keeps the order flag when
// the sender is above the recipient, and otherwise says why the message goes
// as a request. A reply is always advice, so the flag does nothing on one.
func (s *Store) checkOrderFlag(tx *sql.Tx, m *protocol.Message) (string, error) {
	if m.Type == protocol.TypeReply {
		return "The order flag was ignored: a reply is advice, not an order.", nil
	}
	_, ok, err := orderAbove(tx, m.From, m.To, s.now())
	if err != nil {
		return "", err
	}
	if !ok {
		return fmt.Sprintf("The order flag was ignored: you are not above %s in the tree, so this went as a request.", sessionLabel(tx, m.To)), nil
	}
	m.IsOrder = true
	return "", nil
}

// authorityNote is agent-net's label for a delivered message: the order note
// for a checked order, the advice note for a reply from above, or nothing. It
// reads the live tree, so a change of lead shows on the next
// delivery, and an order whose sender has since left the tree loses its label.
func (s *Store) authorityNote(m protocol.Message) (string, error) {
	return authorityNoteFor(s.db, m, s.now())
}

func authorityNoteFor(q leadDB, m protocol.Message, now time.Time) (string, error) {
	if m.Type == protocol.TypeReply {
		_, ok, err := orderAbove(q, m.From, m.To, now)
		if err != nil || !ok {
			return "", err
		}
		return protocol.AdviceNote, nil
	}
	if !m.IsOrder {
		return "", nil
	}
	info, ok, err := orderAbove(q, m.From, m.To, now)
	if err != nil || !ok {
		return "", err
	}
	return protocol.OrderNote(info), nil
}
