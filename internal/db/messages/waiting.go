package messages

import (
	"database/sql"

	"github.com/niparis/agent-net/internal/protocol"
)

type rowsQuerier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// PendingWake lists the stored messages that wait for an offline session of the
// node whose harness can be woken. It is here because it appends to SelectSQL.
func PendingWake(q rowsQuerier, node string, now int64) ([]protocol.Message, error) {
	return listMessages(q, ` JOIN sessions r ON r.id=m.recipient
 WHERE r.node_id=? AND r.online=0 AND r.harness IN ('claude','codex','opencode','agy') AND r.worker=''
 AND r.wake_failed_at=0
 AND m.state='stored' AND m.expires_at>? ORDER BY m.created_at,m.rowid`, node, now)
}

// StoredFor lists the stored messages that still wait for a session.
func StoredFor(q rowsQuerier, session string, now int64) ([]protocol.Message, error) {
	return listMessages(q, ` WHERE m.recipient=? AND m.state='stored' AND m.expires_at>? ORDER BY m.created_at,m.rowid`, session, now)
}

func listMessages(q rowsQuerier, suffix string, args ...any) ([]protocol.Message, error) {
	rows, err := q.Query(SelectSQL+suffix, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []protocol.Message
	for rows.Next() {
		m, err := ScanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
