package gateway

import (
	dbmessages "github.com/niparis/agent-net/internal/db/messages"
	"github.com/niparis/agent-net/internal/protocol"
)

// withdrawForStoppedWorker takes back the messages still waiting for a
// stopped worker, so none of them starts it again.
func (s *Store) withdrawForStoppedWorker(sessionID string) ([]protocol.Message, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	ids, err := dbmessages.StoppedWorkerIDs(tx, sessionID)
	if err != nil {
		return nil, err
	}
	now := s.now().UnixNano()
	var out []protocol.Message
	for _, id := range ids {
		m, ok, err := s.message(tx, "m.id=?", id)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if err := s.withdrawOne(tx, m, now); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for _, m := range out {
		s.Event("msg.withdrawn", "", m.To, m.ID, "worker stopped")
	}
	return out, nil
}
