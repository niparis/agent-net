package nodes

import (
	"database/sql"
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The statements in this file are built at run time or read a pragma. sqlc
// cannot type either, so they are written by hand (decision 0233).

// EventQuery selects events. Empty fields match everything; Limit always
// applies.
type EventQuery struct {
	// NodeIDs matches events of these nodes, of their sessions and of messages
	// to or from those sessions.
	NodeIDs []string
	Session string
	// Kind matches exactly, or as a prefix up to a dot.
	Kind string
	// Since keeps events at or after this time in Unix nanoseconds. Nil keeps
	// all.
	Since *int64
	// AfterID keeps events with a larger ID and takes the first Limit of them.
	// Without it the newest Limit events are taken.
	AfterID int64
	Limit   int
}

// QueryEvents returns the events f selects, oldest first.
func QueryEvents(q Querier, f EventQuery) ([]protocol.Event, error) {
	where := []string{"1=1"}
	var args []any
	if len(f.NodeIDs) > 0 {
		in := strings.TrimSuffix(strings.Repeat("?,", len(f.NodeIDs)), ",")
		where = append(where, `(e.node_id IN (`+in+`)
			OR e.session_id IN (SELECT id FROM sessions WHERE node_id IN (`+in+`))
			OR e.message_id IN (SELECT m.id FROM messages m WHERE
				m.sender IN (SELECT id FROM sessions WHERE node_id IN (`+in+`))
				OR m.recipient IN (SELECT id FROM sessions WHERE node_id IN (`+in+`))))`)
		for i := 0; i < 4; i++ {
			for _, id := range f.NodeIDs {
				args = append(args, id)
			}
		}
	}
	if f.Session != "" {
		where = append(where, `(e.session_id = ? OR e.message_id IN (SELECT id FROM messages WHERE sender = ? OR recipient = ?))`)
		args = append(args, f.Session, f.Session, f.Session)
	}
	if f.Kind != "" {
		where = append(where, `(e.kind = ? OR substr(e.kind, 1, ?) = ?)`)
		args = append(args, f.Kind, len(f.Kind)+1, f.Kind+".")
	}
	if f.Since != nil {
		where = append(where, `e.at >= ?`)
		args = append(args, *f.Since)
	}
	order := "DESC"
	if f.AfterID > 0 {
		where = append(where, `e.id > ?`)
		args = append(args, f.AfterID)
		order = "ASC"
	}
	args = append(args, f.Limit)
	rows, err := q.Query(`SELECT e.id, e.at, e.kind, e.node_id, COALESCE(n.hostname,''), e.session_id, e.message_id, e.detail
		FROM events e LEFT JOIN nodes n ON n.id = e.node_id
		WHERE `+strings.Join(where, " AND ")+` ORDER BY e.id `+order+` LIMIT ?`, args...)
	return scanEvents(rows, err, order, func(e *protocol.Event, at *int64) []any {
		return []any{&e.ID, at, &e.Kind, &e.NodeID, &e.Hostname, &e.SessionID, &e.MessageID, &e.Detail}
	}, func(e *protocol.Event, at time.Time) { e.Time = at })
}

// FeedQuery selects events of the public feed.
type FeedQuery struct {
	// Kinds are kind prefixes up to a dot. At least one is needed.
	Kinds []string
	// AfterID keeps events with a larger ID and takes the first Limit of them.
	// Without it the newest Limit events are taken.
	AfterID int64
	// BeforeID keeps events with a smaller ID. Zero keeps all.
	BeforeID int64
	Limit    int
}

// FeedEvents returns the events f selects, oldest first, with both ends of
// the message an event names.
func FeedEvents(q Querier, f FeedQuery) ([]protocol.FeedEvent, error) {
	var kinds []string
	var args []any
	for _, k := range f.Kinds {
		kinds = append(kinds, `substr(e.kind, 1, ?) = ?`)
		args = append(args, len(k)+1, k+".")
	}
	where := `(` + strings.Join(kinds, " OR ") + `)`
	order := "DESC"
	if f.AfterID > 0 {
		where += ` AND e.id > ?`
		args = append(args, f.AfterID)
		order = "ASC"
	}
	if f.BeforeID > 0 {
		where += ` AND e.id < ?`
		args = append(args, f.BeforeID)
	}
	args = append(args, f.Limit)
	rows, err := q.Query(`SELECT e.id, e.at, e.kind, e.node_id, COALESCE(n.hostname,''), e.session_id, e.message_id, e.detail,
		COALESCE(m.sender,''), COALESCE(m.recipient,''), COALESCE(m.type,''), COALESCE(m.parent_id,''), COALESCE(m.sender_cto,0), COALESCE(m.conversation_id,''), COALESCE(m.owner_approved,0), COALESCE(src.harness,'') = 'owner', COALESCE(src.harness,'') = 'owner', COALESCE(dst.harness,'') = 'owner'
		FROM events e LEFT JOIN nodes n ON n.id = e.node_id LEFT JOIN messages m ON m.id = e.message_id AND e.message_id != '' LEFT JOIN sessions src ON src.id=m.sender LEFT JOIN sessions dst ON dst.id=m.recipient
		WHERE `+where+` ORDER BY e.id `+order+` LIMIT ?`, args...)
	return scanEvents(rows, err, order, func(e *protocol.FeedEvent, at *int64) []any {
		return []any{&e.ID, at, &e.Kind, &e.NodeID, &e.Hostname, &e.SessionID, &e.MessageID, &e.Detail,
			&e.From, &e.To, &e.Type, &e.Parent, &e.FromCTO, &e.ConversationID, &e.OwnerApproved, &e.Voice, &e.SenderOwner, &e.RecipientOwner}
	}, func(e *protocol.FeedEvent, at time.Time) { e.Time = at })
}

// scanEvents reads event rows and turns a newest-first answer around. The
// result is empty, never nil: both event lists go out as JSON.
func scanEvents[E any](rows *sql.Rows, err error, order string, dest func(*E, *int64) []any, stamp func(*E, time.Time)) ([]E, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []E{}
	for rows.Next() {
		var e E
		var at int64
		if err := rows.Scan(dest(&e, &at)...); err != nil {
			return nil, err
		}
		stamp(&e, time.Unix(0, at).UTC())
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if order == "DESC" {
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	return out, nil
}

// WorkerProjectCandidate is one place a project name can come from.
type WorkerProjectCandidate struct {
	Name string
	// Explicit is a name that is a project on its own, with no folder.
	Explicit bool
	Root     string
	// GraphExcluded is 2 for a folder its daemon checked and 0 for one it did
	// not.
	GraphExcluded int
}

// WorkerProjectCandidates lists every project name the graph knows, by name.
// legacy reads the explicit names from the old graph_nodes table. It takes the
// caller's transaction, so a migration can use it without a second connection.
func WorkerProjectCandidates(q interface {
	Querier
	RowQuerier
}, legacy bool) ([]WorkerProjectCandidate, error) {
	var hasArchive bool
	if err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('sessions') WHERE name='archived_at')`).Scan(&hasArchive); err != nil {
		return nil, err
	}
	return workerProjectCandidates(q, legacy, hasArchive)
}

// WorkerProjectCandidatesCurrent is WorkerProjectCandidates when the schema is
// already migrated, so it does not query pragma_table_info (which a recorded
// read cannot describe).
func WorkerProjectCandidatesCurrent(q Querier) ([]WorkerProjectCandidate, error) {
	return workerProjectCandidates(q, false, true)
}

func workerProjectCandidates(q Querier, legacy, hasArchive bool) ([]WorkerProjectCandidate, error) {
	filter := ""
	if hasArchive {
		filter = "archived_at=0 AND "
	}
	// The explicit nodes: the repos with a charter value. A name that comes from
	// several branches is kept once by the caller.
	explicit := `SELECT scope AS name FROM charter_values WHERE level='repo'`
	if legacy {
		explicit = `SELECT name FROM graph_nodes`
	}
	rows, err := q.Query(`SELECT name,1,'',2 FROM (` + explicit + `)
 UNION ALL SELECT name,0,path,graph_excluded FROM projects WHERE graph_excluded<>1
 UNION ALL SELECT repo_project,0,repo_root,graph_excluded FROM sessions WHERE ` + filter + `graph_excluded<>1 AND repo_project<>''
 UNION ALL SELECT source,1,'',2 FROM graph_edges WHERE source<>'*'
 UNION ALL SELECT target,1,'',2 FROM graph_edges ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WorkerProjectCandidate
	for rows.Next() {
		var c WorkerProjectCandidate
		if err := rows.Scan(&c.Name, &c.Explicit, &c.Root, &c.GraphExcluded); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SetNodeOS records the operating system reported by node id.
func SetNodeOS(q interface {
	Exec(string, ...any) (sql.Result, error)
}, id, osName string) error {
	_, err := q.Exec(`UPDATE nodes SET os = ? WHERE id = ?`, osName, id)
	return err
}
