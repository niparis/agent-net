package messages

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/niparis/agent-net/internal/protocol"
)

// SelectSQL selects a message row, with the sender's display fields and the
// last delivery detail. Reads that need a WHERE clause built at run time
// append to it, so it is not in queries.sql.
const SelectSQL = `SELECT m.id, m.conversation_id, m.parent_id, m.sender, m.recipient, m.type, m.body, m.hop,
	m.idem_key, m.created_at, m.expires_at, m.state, COALESCE((SELECT d.detail FROM deliveries d WHERE d.message_id=m.id AND d.state=m.state ORDER BY d.rowid DESC LIMIT 1),'') || COALESCE((SELECT ' (retry ' || attempts || ' scheduled)' FROM delivery_retries WHERE message_id=m.id AND m.state='failed'),''),
	COALESCE(s.name,''), COALESCE(s.harness, ''), COALESCE(s.worker, '') != '', m.sender_cto, m.owner_approved, m.approval_note,
	m.files, m.worker_task,
	m.urgent, m.held_for_busy, m.batch_json, m.batch_id
	FROM messages m LEFT JOIN sessions s ON s.id = m.sender`

// ScanMessage reads one row of SelectSQL.
func ScanMessage(sc interface{ Scan(...any) error }) (protocol.Message, error) {
	var m protocol.Message
	var created, expires int64
	var files, batchJSON string
	var workerTask sql.NullBool
	err := sc.Scan(&m.ID, &m.ConversationID, &m.ParentID, &m.From, &m.To, &m.Type, &m.Body, &m.Hop,
		&m.IdempotencyKey, &created, &expires, &m.State, &m.DeliveryDetail, &m.FromName, &m.FromHarness, &m.FromWorker, &m.FromCTO, &m.OwnerApproved, &m.ApprovalNote, &files, &workerTask,
		&m.Urgent, &m.HeldForBusy, &batchJSON, &m.BatchCarrier)
	if workerTask.Valid {
		m.WorkerTask = &workerTask.Bool
	}
	if err == nil && files != "" {
		if jerr := json.Unmarshal([]byte(files), &m.Files); jerr != nil {
			err = fmt.Errorf("message %s: stored files: %w", m.ID, jerr)
		}
	}
	if err == nil && batchJSON != "" {
		if jerr := json.Unmarshal([]byte(batchJSON), &m.Batch); jerr != nil {
			err = fmt.Errorf("message %s: stored batch: %w", m.ID, jerr)
		}
	}
	if m.FromCTO {
		m.FromHarness = "cto"
	}
	if m.From == "agent-net" {
		m.FromName, m.FromHarness = "agent-net", "agent-net"
	}
	m.CreatedAt = time.Unix(0, created).UTC()
	m.ExpiresAt = time.Unix(0, expires).UTC()
	return m, err
}

// ByWhere returns the message the WHERE clause picks, or false when it picks
// none. Several callers build the clause at run time, so the text is not a
// sqlc statement.
func ByWhere(q DBTX, where string, args ...any) (protocol.Message, bool, error) {
	m, err := ScanMessage(q.QueryRowContext(context.Background(), SelectSQL+" WHERE "+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return m, false, nil
	}
	return m, err == nil, err
}

// ByID returns one message by its id.
func ByID(q DBTX, id string) (protocol.Message, bool, error) {
	return ByWhere(q, "m.id=?", id)
}

// MessagesPage lists the messages that involve one session of the node, newest
// first, with the total the WHERE clause holds. The peer filter and the
// conversation filter are added to an IN list and a WHERE at run time, so the
// query is here and not in queries.sql.
func MessagesPage(db DBTX, nodeID string, q protocol.QueryMessages) ([]protocol.Message, int, error) {
	where := `(m.sender IN (SELECT id FROM sessions WHERE node_id = ?) OR m.recipient IN (SELECT id FROM sessions WHERE node_id = ?))`
	args := []any{nodeID, nodeID}
	withMatched := ""
	joinMatched := ""
	countQuery := `SELECT count(*) FROM messages m WHERE ` + where
	if q.SessionID != "" {
		if q.Peer != "" {
			rows, err := db.QueryContext(context.Background(), `SELECT id, name FROM sessions WHERE name <> ''`)
			if err != nil {
				return nil, 0, err
			}
			for rows.Next() {
				var id, name string
				if err := rows.Scan(&id, &name); err != nil {
					rows.Close()
					return nil, 0, err
				}
				if strings.EqualFold(name, q.Peer) {
					q.PeerIDs = append(q.PeerIDs, id)
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return nil, 0, err
			}
		}
		withMatched, args = sessionMessagesMatchedPeerSQL(q.SessionID, q.ConversationID, q.Peer, q.PeerIDs)
		joinMatched = ` JOIN matched ON matched.rid = m.rowid`
		where = `1 = 1`
		countQuery = withMatched + ` SELECT count(*) FROM matched`
	}
	if q.ConversationID != "" && q.SessionID == "" {
		where += ` AND m.conversation_id = ?`
		args = append(args, q.ConversationID)
	}
	var total int
	if err := db.QueryRowContext(context.Background(), countQuery, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	args = append(args, q.Limit, q.Offset)
	pageCTE := `WITH page(rid, created_at) AS MATERIALIZED (SELECT m.rowid, m.created_at FROM messages m` + joinMatched + ` WHERE ` + where + ` ORDER BY m.created_at DESC, m.rowid DESC LIMIT ? OFFSET ?)`
	if withMatched != "" {
		pageCTE = withMatched + `, page(rid, created_at) AS MATERIALIZED (SELECT m.rowid, m.created_at FROM messages m` + joinMatched + ` WHERE ` + where + ` ORDER BY m.created_at DESC, m.rowid DESC LIMIT ? OFFSET ?)`
	}
	rows, err := db.QueryContext(context.Background(), pageCTE+SelectSQL+` JOIN page ON page.rid = m.rowid ORDER BY page.created_at DESC, page.rid DESC`, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []protocol.Message{}
	for rows.Next() {
		m, err := ScanMessage(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, m)
	}
	return out, total, rows.Err()
}

func sessionMessagesMatchedPeerSQL(sessionID, conversationID, peer string, peerIDs []string) (string, []any) {
	query := `WITH matched(rid) AS (
		SELECT rowid FROM messages WHERE sender = ?`
	args := []any{sessionID}
	if conversationID != "" {
		query += ` AND conversation_id = ?`
		args = append(args, conversationID)
	}
	if peer != "" {
		ids, _ := json.Marshal(append(peerIDs, peer))
		query += ` AND (sender IN (SELECT value FROM json_each(?)) OR recipient IN (SELECT value FROM json_each(?)))`
		args = append(args, string(ids), string(ids))
	}
	query += ` UNION SELECT rowid FROM messages WHERE recipient = ?`
	args = append(args, sessionID)
	if conversationID != "" {
		query += ` AND conversation_id = ?`
		args = append(args, conversationID)
	}
	if peer != "" {
		ids, _ := json.Marshal(append(peerIDs, peer))
		query += ` AND (sender IN (SELECT value FROM json_each(?)) OR recipient IN (SELECT value FROM json_each(?)))`
		args = append(args, string(ids), string(ids))
	}
	return query + `)`, args
}

// MatchedSessionSQL is the thread of one session as a CTE, with no peer
// filter.
func MatchedSessionSQL(sessionID, conversationID string) (string, []any) {
	return sessionMessagesMatchedPeerSQL(sessionID, conversationID, "", nil)
}

// MatchedSessionPeerSQL is the same CTE with a peer filter.
func MatchedSessionPeerSQL(sessionID, conversationID, peer string, peerIDs []string) (string, []any) {
	return sessionMessagesMatchedPeerSQL(sessionID, conversationID, peer, peerIDs)
}

// workerNoticeLifecycleSQL is true for a worker notice that carries no content
// of its own: a start that is queued or has begun, or a start that never
// became a worker, or a difficulty assessment. The list skips these messages
// as rows and as activity, but the worker's conversation still shows them.
// The generated worker_lifecycle column is the stored, indexed form of this
// check; changing one means a new migration for the other.
func workerNoticeLifecycleSQL(alias string) string {
	return `(` + alias + `.body LIKE '[agent-net worker notice]%' AND (
	instr(` + alias + `.body, char(10)||'status: started'||char(10)) > 0 OR
	instr(` + alias + `.body, char(10)||'status: difficulty'||char(10)) > 0 OR
	instr(` + alias + `.body, char(10)||'status: queued'||char(10)) > 0 OR
	instr(` + alias + `.body, char(10)||'status: not started'||char(10)) > 0))`
}

// ConversationsNormalWhere is the stored-row filter for one alias. It drops
// empty conversation ids, worker lifecycle notices, and every conversation a
// worker took part in (a worker message carries worker_side, and the whole
// conversation groups under the worker row instead). The worker conversations
// are found through messages_worker_conversations, so a page does not read the
// message bodies.
func ConversationsNormalWhere(alias string) string {
	return ConversationsRowWhere(alias) + `
		AND ` + alias + `.conversation_id NOT IN (
			SELECT w.conversation_id FROM messages w INDEXED BY messages_worker_conversations
			WHERE w.worker_side <> '')`
}

// ConversationsRowWhere is the stored-row filter for the rows of a thread that
// has already been classified: the page kept only normal threads, so the
// conversation-wide worker test is settled and only the row flags remain.
func ConversationsRowWhere(alias string) string {
	return alias + `.conversation_id <> '' AND ` + alias + `.worker_lifecycle = 0
		AND ` + alias + `.worker_side = ''`
}

// ConversationsPageSQL builds one keyset page of stored threads. It groups by
// the stored pair_gid column, so messages_pair_gid supplies both the thread
// order and the latest row of each page thread. The count and the flags read
// only the page's thread ids, never the whole table, and no window function
// walks every message. normalWhere filters alias m and systemWhere filters
// alias b.
func ConversationsPageSQL(normalWhere, systemWhere, cursor string, limit int) (string, []any) {
	// COUNT(*) OVER () counts the groups before the cursor and the limit, so
	// the same scan that orders the page also supplies its total.
	sqlText := `WITH page_groups AS MATERIALIZED (
		SELECT m.pair_gid AS gid, MAX(m.created_at) AS last_at, COUNT(*) OVER () AS total
		FROM messages m INDEXED BY messages_normal_threads WHERE ` + normalWhere + `
		GROUP BY m.pair_gid
	),
	page AS (
		SELECT gid, last_at, total FROM page_groups`
	args := []any{}
	if at, id, ok := ParseConversationCursor(cursor); ok {
		sqlText += ` WHERE last_at < ? OR (last_at = ? AND gid < ?)`
		args = append(args, at, at, id)
	}
	sqlText += ` ORDER BY last_at DESC, gid DESC LIMIT ?),
	latest AS MATERIALIZED (
		SELECT p.gid,
			(SELECT m.rowid FROM messages m INDEXED BY messages_normal_threads
				WHERE m.pair_gid = p.gid AND m.created_at = p.last_at AND ` + ConversationsRowWhere("m") + `
				ORDER BY m.rowid DESC LIMIT 1) AS rid
		FROM page p
	),
	totals AS MATERIALIZED (
		SELECT m.pair_gid AS gid, COUNT(*) AS n, MAX(m.blocked) AS blocked,
			MAX(CASE WHEN m.sender = 'agent-net' THEN 1 ELSE 0 END) AS system,
			MAX(CASE WHEN m.owner_approved <> 0
				OR EXISTS (SELECT 1 FROM sessions o WHERE o.id = m.sender AND o.harness = 'owner')
				THEN 1 ELSE 0 END) AS direct_owner
		FROM page p
		CROSS JOIN messages m INDEXED BY messages_normal_threads ON m.pair_gid = p.gid
		WHERE ` + ConversationsRowWhere("m") + `
		GROUP BY m.pair_gid
	),
	sys AS MATERIALIZED (
		SELECT p.gid,
			(SELECT b.body FROM messages b INDEXED BY messages_normal_threads
				WHERE b.pair_gid = p.gid AND b.sender = 'agent-net'
				AND ` + systemWhere + ` ORDER BY b.created_at DESC, b.rowid DESC LIMIT 1) AS body,
			(SELECT b.recipient FROM messages b INDEXED BY messages_normal_threads
				WHERE b.pair_gid = p.gid AND b.sender = 'agent-net'
				AND ` + systemWhere + ` ORDER BY b.created_at DESC, b.rowid DESC LIMIT 1) AS recipient
		FROM page p
		WHERE p.gid IN (SELECT gid FROM totals WHERE system <> 0)
	)
	SELECT p.gid, p.last_at, m.id, m.sender, m.recipient, m.body, m.state, m.sender_cto, m.type, t.n,
		COALESCE(fs.name,''),
		COALESCE(rs.name,''),
		COALESCE(fs.harness, ''), COALESCE(rs.harness, ''),
		CASE WHEN t.direct_owner <> 0 THEN 1 ELSE 0 END, t.blocked, t.system,
		COALESCE(s.body, ''), COALESCE(s.recipient, ''), p.total
	FROM page p
	JOIN latest l ON l.gid = p.gid
	JOIN messages m ON m.rowid = l.rid
	JOIN totals t ON t.gid = p.gid
	LEFT JOIN sys s ON s.gid = p.gid
	LEFT JOIN sessions fs ON fs.id = m.sender
	LEFT JOIN sessions rs ON rs.id = m.recipient
	ORDER BY p.last_at DESC, p.gid DESC`
	return sqlText, append(args, limit)
}

// ConversationsWorkerPageSQL builds one keyset page of worker threads. A
// worker's messages carry its id in worker_side, so the page walks
// messages_worker_side in worker order: one index-only pass groups the whole
// history, and only the latest message of each page row is read from the
// table for its body. The activity count and the blocked flag come from the
// same index, never from a body.
func ConversationsWorkerPageSQL(cursor string, limit int) (string, []any) {
	sqlText := `WITH grp AS MATERIALIZED (
		SELECT m.worker_side AS sid,
			MAX(CASE WHEN m.worker_lifecycle = 0 THEN m.created_at END) AS last_at
		FROM messages m INDEXED BY messages_worker_side
		WHERE m.worker_side <> '' AND m.conversation_id <> ''
		GROUP BY m.worker_side
	),
	counted AS MATERIALIZED (
		SELECT 'worker:' || sid AS gid, sid, last_at, COUNT(*) OVER () AS total
		FROM grp WHERE last_at IS NOT NULL
	),
	page AS (
		SELECT gid, sid, last_at, total FROM counted`
	args := []any{}
	if at, id, ok := ParseConversationCursor(cursor); ok {
		sqlText += ` WHERE last_at < ? OR (last_at = ? AND gid < ?)`
		args = append(args, at, at, id)
	}
	sqlText += ` ORDER BY last_at DESC, gid DESC LIMIT ?),
	latest AS MATERIALIZED (
		SELECT p.gid, p.last_at, p.total,
			(SELECT m.rowid FROM messages m INDEXED BY messages_worker_side
				WHERE m.worker_side = p.sid AND m.conversation_id <> ''
					AND m.worker_lifecycle = 0
				ORDER BY m.created_at DESC, m.rowid DESC LIMIT 1) AS rid,
			(SELECT COUNT(*) FROM messages m INDEXED BY messages_worker_side
				WHERE m.worker_side = p.sid AND m.conversation_id <> ''
					AND m.worker_lifecycle = 0) AS n,
			(SELECT MAX(m.blocked) FROM messages m INDEXED BY messages_worker_side
				WHERE m.worker_side = p.sid AND m.conversation_id <> '') AS blocked
		FROM page p
	)
	SELECT p.gid, p.last_at, m.id, m.sender, m.recipient, m.body, m.state, m.sender_cto, m.type, p.n,
		COALESCE(fs.name,''),
		COALESCE(rs.name,''),
		COALESCE(fs.harness, ''), COALESCE(rs.harness, ''), 0,
		CASE WHEN p.blocked <> 0 THEN 1 ELSE 0 END, 0, '', '', p.total
	FROM latest p
	JOIN messages m ON m.rowid = p.rid
	LEFT JOIN sessions fs ON fs.id = m.sender
	LEFT JOIN sessions rs ON rs.id = m.recipient
	ORDER BY p.last_at DESC, p.gid DESC`
	return sqlText, append(args, limit)
}

// ConversationsWorkerCountSQL counts the worker threads with activity. It runs
// only at a cursor boundary where the page query returned no row to carry its
// total.
const ConversationsWorkerCountSQL = `SELECT COUNT(*) FROM (
	SELECT m.worker_side FROM messages m INDEXED BY messages_worker_side
	WHERE m.worker_side <> '' AND m.conversation_id <> '' AND m.worker_lifecycle = 0
	GROUP BY m.worker_side)`

// ConversationsPage lists every stored thread, newest activity first, with a
// keyset cursor, and counts the threads. The caller adds the in-memory version,
// which is the store's, not the database's.
func ConversationsPage(db DBTX, q protocol.QueryConversations) (protocol.ConversationPage, error) {
	page := protocol.ConversationPage{Conversations: []protocol.ConversationView{}}
	normalWhere := ConversationsNormalWhere("m")
	sqlText, args := ConversationsPageSQL(normalWhere, ConversationsNormalWhere("b"), q.Cursor, q.Limit+1)
	normal, total, err := scanConversations(db, sqlText, args...)
	if err != nil {
		return page, err
	}
	page.Total = total
	if total == 0 && q.Cursor != "" {
		// The normal page ended before the worker rows did, so no row carried
		// the thread count. Ask for it once, only on that boundary.
		countSQL := `SELECT COUNT(DISTINCT m.pair_gid) FROM messages m INDEXED BY messages_pair_gid WHERE ` + normalWhere
		if err := db.QueryRowContext(context.Background(), countSQL).Scan(&page.Total); err != nil {
			return page, err
		}
	}
	// The burst spread reads every message of every row on the page. The list
	// row does not need it, and a TUI page holds hundreds of rows, so the lite
	// read leaves it out.
	if !q.Lite {
		if err := fillHourlySpread(db, normal, ConversationsRowWhere("m")); err != nil {
			return page, err
		}
	}
	rows := normal

	workerSQL, wargs := ConversationsWorkerPageSQL(q.Cursor, q.Limit+1)
	workerRows, workerTotal, err := scanConversations(db, workerSQL, wargs...)
	if err != nil {
		return page, err
	}
	if len(workerRows) == 0 && q.Cursor != "" {
		// Same boundary as the normal page: no worker row carried the total.
		if err := db.QueryRowContext(context.Background(), ConversationsWorkerCountSQL).Scan(&workerTotal); err != nil {
			return page, err
		}
	}
	page.Total += workerTotal
	rows = append(rows, workerRows...)
	if q.Lite {
		ShortenConversationRows(rows)
	}

	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].At.Equal(rows[j].At) {
			return rows[i].ID > rows[j].ID
		}
		return rows[i].At.After(rows[j].At)
	})
	if len(rows) > q.Limit {
		rows = rows[:q.Limit]
		last := rows[len(rows)-1]
		page.Next = fmt.Sprintf("%d|%s", last.At.UnixNano(), last.ID)
	}
	page.Conversations = rows
	return page, nil
}

// conversationListRunes is how much of a last line a list row keeps. The row
// clips the text to the panel anyway, and the full line is one keystroke away
// in the conversation the thread opens.
const conversationListRunes = 100

// ShortenConversationRows cuts the long text a list row never draws in full.
func ShortenConversationRows(rows []protocol.ConversationView) {
	for i := range rows {
		rows[i].LastLine = cutRunes(rows[i].LastLine, conversationListRunes)
		rows[i].SystemLine = cutRunes(rows[i].SystemLine, conversationListRunes)
		rows[i].Task = cutRunes(rows[i].Task, conversationListRunes)
	}
}

func cutRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// scanConversations reads the rows both conversation queries select. The last
// column is the total number of grouped rows, which the page query counts in
// the same pass as the groups; the worker query passes 0.
func scanConversations(db DBTX, sqlText string, args ...any) ([]protocol.ConversationView, int, error) {
	rows, err := db.QueryContext(context.Background(), sqlText, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []protocol.ConversationView{}
	var total int
	for rows.Next() {
		var v protocol.ConversationView
		var at int64
		var senderCTO, ownerNamed, blocked, system int
		var typ string
		if err := rows.Scan(&v.ID, &at, &v.LastMessageID, &v.From, &v.To, &v.LastLine, &v.State,
			&senderCTO, &typ, &v.Count, &v.FromName, &v.ToName,
			&v.FromHarness, &v.ToHarness, &ownerNamed, &blocked, &system, &v.SystemLine, &v.SystemTo,
			&total); err != nil {
			return nil, 0, err
		}
		v.Type = typ
		v.At = time.Unix(0, at).UTC()
		v.LastLine = ConversationLine(v.LastLine)
		v.SystemLine = ConversationLine(v.SystemLine)
		v.FromCTO = senderCTO != 0
		v.OwnerNamed = ownerNamed != 0
		v.Blocked = blocked != 0
		v.System = system != 0
		out = append(out, v)
	}
	return out, total, rows.Err()
}

// fillHourlySpread sets PeakHour and MedianHour on each row. The Messages tab
// marks a burst when a thread's busiest hour holds at least 20 messages and is
// more than three times its median hourly count. One read for the whole page,
// never one per row.
func fillHourlySpread(db DBTX, rows []protocol.ConversationView, rowWhere string) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]string, 0, len(rows))
	seen := map[string]bool{}
	for _, r := range rows {
		if r.ID == "" || seen[r.ID] {
			continue
		}
		seen[r.ID] = true
		ids = append(ids, r.ID)
	}
	if len(ids) == 0 {
		return nil
	}
	values := strings.TrimSuffix(strings.Repeat("(?),", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	// created_at is nanoseconds; an hour is 3.6e12 of them. pair_gid carries
	// the pair or conversation id, so the spread is over the same group the
	// row shows. The join seeks each page thread on the index; the IN-list form
	// made SQLite sort every match in a temporary tree.
	query := `WITH ids(gid) AS (VALUES ` + values + `)
		SELECT m.pair_gid, m.created_at / 3600000000000 AS hour, COUNT(*)
		FROM ids JOIN messages m INDEXED BY messages_normal_threads ON m.pair_gid = ids.gid
		WHERE ` + rowWhere + `
		GROUP BY m.pair_gid, hour`
	got, err := db.QueryContext(context.Background(), query, args...)
	if err != nil {
		return err
	}
	defer got.Close()
	counts := map[string][]int{}
	for got.Next() {
		var id string
		var hour, n int64
		if err := got.Scan(&id, &hour, &n); err != nil {
			return err
		}
		counts[id] = append(counts[id], int(n))
	}
	if err := got.Err(); err != nil {
		return err
	}
	for i := range rows {
		hours := counts[rows[i].ID]
		rows[i].PeakHour, rows[i].MedianHour = hourlySpread(hours)
	}
	return nil
}

// hourlySpread returns the busiest hour's count and the median hourly count.
func hourlySpread(hours []int) (peak, median int) {
	if len(hours) == 0 {
		return 0, 0
	}
	sorted := append([]int(nil), hours...)
	sort.Ints(sorted)
	peak = sorted[len(sorted)-1]
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		median = sorted[mid]
	} else {
		median = (sorted[mid-1] + sorted[mid]) / 2
	}
	return peak, median
}

// FirstTask is the first task message of a worker: its caller and its body.
type FirstTask struct{ Caller, Body string }

// WorkerFirstTasks reads the first task message of every worker in one read.
// The IN list grows with the page, so the text is here.
func WorkerFirstTasks(db DBTX, sessions []string) (map[string]FirstTask, error) {
	args := make([]any, len(sessions))
	for i, session := range sessions {
		args[i] = session
	}
	values := strings.TrimSuffix(strings.Repeat("(?),", len(sessions)), ",")
	got, err := db.QueryContext(context.Background(), `SELECT f.recipient, f.sender, m.body FROM (
		SELECT m.recipient AS recipient, m.sender AS sender, m.rowid AS rid,
			ROW_NUMBER() OVER (PARTITION BY m.recipient ORDER BY m.created_at ASC, m.rowid ASC) AS rn
		FROM messages m
		WHERE m.recipient IN (`+values+`) AND m.conversation_id <> '' AND NOT `+workerNoticeLifecycleSQL("m")+`
	) f JOIN messages m ON m.rowid = f.rid WHERE f.rn = 1`, args...)
	if err != nil {
		return nil, err
	}
	defer got.Close()
	first := map[string]FirstTask{}
	for got.Next() {
		var session string
		var t FirstTask
		if err := got.Scan(&session, &t.Caller, &t.Body); err != nil {
			return nil, err
		}
		first[session] = t
	}
	return first, got.Err()
}

// ConversationMessages returns every stored message of one conversation,
// newest first. A "worker:<session>" ID returns every message that involves
// that worker, including the lifecycle notices the list hides. Three shapes
// share SelectSQL, so the SQL is here and not in queries.sql.
func ConversationMessages(db DBTX, conversationID string, limit int) ([]protocol.Message, error) {
	sqlText := SelectSQL + `
		WHERE m.conversation_id = ? ORDER BY m.created_at DESC, m.rowid DESC LIMIT ?`
	args := []any{conversationID, limit}
	if session, ok := strings.CutPrefix(conversationID, "worker:"); ok && session != "" {
		sqlText = SelectSQL + `
			WHERE m.sender = ? OR m.recipient = ? ORDER BY m.created_at DESC, m.rowid DESC LIMIT ?`
		args = []any{session, session, limit}
	} else if strings.HasPrefix(conversationID, "pair:") {
		sqlText = SelectSQL + `
			WHERE m.pair_gid = ? ORDER BY m.created_at DESC, m.rowid DESC LIMIT ?`
		args = []any{conversationID, limit}
	}
	rows, err := db.QueryContext(context.Background(), sqlText, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []protocol.Message{}
	for rows.Next() {
		m, err := ScanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ParseConversationCursor reads the Next value of a page.
func ParseConversationCursor(cursor string) (int64, string, bool) {
	at, id, ok := strings.Cut(cursor, "|")
	if !ok || id == "" {
		return 0, "", false
	}
	n, err := strconv.ParseInt(at, 10, 64)
	if err != nil {
		return 0, "", false
	}
	return n, id, true
}

// ConversationLine keeps the first line of a body for a list row: no control
// characters, no line break, and at most 200 characters.
func ConversationLine(body string) string {
	line, _, _ := strings.Cut(body, "\n")
	line = strings.Map(func(r rune) rune {
		switch {
		case r == '\r' || r == '\t':
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, strings.TrimSpace(line))
	if r := []rune(line); len(r) > 200 {
		line = string(r[:199]) + "…"
	}
	return line
}

// Pending reads the undelivered messages for the node's online sessions,
// oldest first. The "held" condition and the state list are built at run time
// (they come from the session store's start holds), so the statement is here.
func Pending(db DBTX, nodeID string, includeDispatched bool, held string, heldArgs []any, now int64) ([]protocol.Message, error) {
	states := `m.state = 'stored'`
	if includeDispatched {
		states = `m.state IN ('stored','dispatched')`
	}
	// The recipient list narrows the scan to this machine's live sessions
	// before any message row is read. Without it SQLite walks every stored
	// message in the file, whichever machine it is for, on each report.
	rows, err := db.QueryContext(context.Background(), SelectSQL+` JOIN sessions r ON r.id = m.recipient
		WHERE NOT `+held+` AND r.node_id = ? AND r.harness <> 'bot' AND r.online = 1 AND `+states+` AND m.expires_at > ?
		AND m.held_for_busy=0 AND m.batch_id=''
		AND m.recipient IN (SELECT id FROM sessions WHERE node_id=? AND harness<>'bot' AND online=1)
		ORDER BY m.urgent DESC, m.created_at, m.rowid`, append(heldArgs, nodeID, now, nodeID)...)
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

// HeldForBusy reads the messages held for one busy session, urgent first, then
// newest.
func HeldForBusy(db DBTX, sessionID string, now int64) ([]protocol.Message, error) {
	rows, err := db.QueryContext(context.Background(), SelectSQL+` WHERE m.recipient=? AND m.held_for_busy=1 AND m.state='stored' AND m.batch_id='' AND m.expires_at>?
		ORDER BY m.urgent DESC, m.created_at DESC, m.rowid DESC`, sessionID, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var held []protocol.Message
	for rows.Next() {
		m, err := ScanMessage(rows)
		if err != nil {
			return nil, err
		}
		held = append(held, m)
	}
	return held, rows.Err()
}

// HeldOffline reads the messages held for a session that is no longer online.
func HeldOffline(db DBTX, now int64) ([]protocol.Message, error) {
	rows, err := db.QueryContext(context.Background(), SelectSQL+` JOIN sessions r ON r.id=m.recipient
		WHERE m.held_for_busy=1 AND m.state='stored' AND m.batch_id='' AND m.expires_at>? AND r.online=0
		ORDER BY m.created_at, m.rowid`, now)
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

// HeldUrgent reads the urgent messages held for a busy session, oldest first.
func HeldUrgent(db DBTX, sessionID string, now int64) ([]protocol.Message, error) {
	rows, err := db.QueryContext(context.Background(), SelectSQL+` WHERE m.recipient=? AND m.held_for_busy=1 AND m.urgent=1 AND m.state='stored'
		AND m.batch_id='' AND m.expires_at>? ORDER BY m.created_at ASC, m.rowid ASC`, sessionID, now)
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

// StuckBusy lists the sessions with a message that has waited longer than the
// hold limit while the session keeps reporting busy.
func StuckBusy(db DBTX, cutoff, now int64) ([]string, error) {
	rows, err := db.QueryContext(context.Background(), `SELECT DISTINCT recipient FROM messages
		WHERE held_for_busy=1 AND state='stored' AND batch_id='' AND held_at>0 AND held_at<=? AND expires_at>?`,
		cutoff, now)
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

// MarkBatchDispatched marks the batch carrier itself and every original it
// carries dispatched. The IN list grows with the batch, so the text is built
// here.
func MarkBatchDispatched(q DBTX, carrierID string, ids []string) error {
	args := []any{carrierID}
	for _, id := range ids {
		args = append(args, id)
	}
	_, err := q.ExecContext(context.Background(), `UPDATE messages SET held_for_busy=0, held_at=0, state='dispatched', batch_id=?
		WHERE id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, args...)
	return err
}

// ConversationHop returns the greatest hop of a conversation a recipient takes
// part in, and how many of its messages the recipient is a side of. The
// numbered placeholders are why the text is here.
func ConversationHop(q DBTX, recipient, conversationID string) (hop int64, found bool, sides int, err error) {
	var maxHop sql.NullInt64
	var n int
	err = q.QueryRowContext(context.Background(), `SELECT MAX(hop), COUNT(CASE WHEN sender=?1 OR recipient=?1 THEN 1 END) FROM messages WHERE conversation_id=?2`,
		recipient, conversationID).Scan(&maxHop, &n)
	return maxHop.Int64, maxHop.Valid, n, err
}

// PendingQuery derives the open requests of the agents. The agent scope is an
// IN list built at run time, so the text is here.
func PendingQuery(scope string) string {
	return `SELECT m.id, m.sender, m.recipient, m.created_at,
 COALESCE(NULLIF(ss.name,''), m.sender), COALESCE(NULLIF(rs.name,''), m.recipient),
 MAX(ss.last_active, ss.harness_activity) <= m.created_at
 AND NOT EXISTS (SELECT 1 FROM messages sent WHERE sent.sender=m.sender AND sent.rowid>m.rowid)
 FROM messages m JOIN sessions ss ON ss.id=m.sender
 JOIN sessions rs ON rs.id=m.recipient
 WHERE m.type='request' AND m.batch_json='' AND m.created_at >= ? AND m.expires_at > ?` + scope + `
 AND m.state IN ('stored','dispatched','delivered','failed','held','held_by_session')
 AND ss.status<>'ended' AND ss.archived_at=0 AND rs.status<>'ended' AND rs.archived_at=0
 AND NOT EXISTS (SELECT 1 FROM messages reply WHERE reply.type IN ('reply','ack') AND reply.rowid>m.rowid
 AND (reply.conversation_id=m.conversation_id OR (reply.sender=m.recipient AND reply.recipient=m.sender)))
 ORDER BY m.created_at, m.id`
}

// WithdrawableStates are the states a message may be taken back from. Three
// statements share the list, and sqlc would need it copied into each, so they
// are here.
const WithdrawableStates = `('stored','dispatched','held','failed')`

// WithdrawableIDs lists the undelivered messages to a recipient up to a time,
// oldest first.
func WithdrawableIDs(q DBTX, recipient string, before int64) ([]string, error) {
	return idsOf(q, `SELECT id FROM messages WHERE recipient=? AND created_at<=? AND state IN `+WithdrawableStates+`
		ORDER BY created_at, rowid`, recipient, before)
}

// StoppedWorkerIDs lists the messages still waiting for a stopped worker.
func StoppedWorkerIDs(q DBTX, recipient string) ([]string, error) {
	return idsOf(q, `SELECT id FROM messages WHERE recipient=? AND state IN `+WithdrawableStates+` ORDER BY created_at, rowid`, recipient)
}

// WithdrawOne marks one message withdrawn when it is still undelivered. The
// state list is the shared one, so the statement is here.
func WithdrawOne(q DBTX, id string, now int64) (int64, error) {
	res, err := q.ExecContext(context.Background(), `UPDATE messages SET state=?, withdrawn_at=?, held_for_busy=0, held_at=0
		WHERE id=? AND state IN `+WithdrawableStates, protocol.StateWithdrawn, now, id)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func idsOf(q DBTX, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(context.Background(), query, args...)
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

// OwnerMessage is what the owner-words reads keep of a message.
type OwnerMessage struct {
	To, From, Type, ParentID, Body string
	WorkerTask                     *bool
	At                             int64
}

// OwnerMessagesTo reads the messages the owner sent to one session. worker_task
// is NULL on most rows and the caller needs that, so the read is here.
func OwnerMessagesTo(q DBTX, harness, session string, since int64, withdrawn, notification, keyPrefix string) ([]OwnerMessage, error) {
	rows, err := q.QueryContext(context.Background(), `SELECT m.body,m.type,m.parent_id,m.worker_task,m.created_at FROM messages m JOIN sessions s ON s.id=m.sender
		WHERE s.harness=? AND m.recipient=? AND m.created_at>=? AND m.state<>? AND m.type<>? AND m.idem_key NOT LIKE ?
		AND NOT EXISTS (SELECT 1 FROM graph_outcomes go WHERE go.overrule_message_id=m.id)`, harness, session, since, withdrawn, notification, keyPrefix+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OwnerMessage
	for rows.Next() {
		var m OwnerMessage
		var workerTask sql.NullBool
		if err := rows.Scan(&m.Body, &m.Type, &m.ParentID, &workerTask, &m.At); err != nil {
			return nil, err
		}
		if workerTask.Valid {
			m.WorkerTask = &workerTask.Bool
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// OwnerMessagesFrom reads the messages one sender wrote. worker_task is NULL on
// most rows and the caller needs that, so the read is here.
func OwnerMessagesFrom(q DBTX, sender string, since int64, withdrawn, notification, keyPrefix string) ([]OwnerMessage, error) {
	rows, err := q.QueryContext(context.Background(), `SELECT recipient, type, parent_id, body, worker_task, created_at FROM messages m
			WHERE sender=? AND created_at>=? AND state<>? AND type<>? AND idem_key NOT LIKE ?
			AND NOT EXISTS (SELECT 1 FROM graph_outcomes go WHERE go.overrule_message_id=m.id)`,
		sender, since, withdrawn, notification, keyPrefix+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OwnerMessage
	for rows.Next() {
		var m OwnerMessage
		var workerTask sql.NullBool
		if err := rows.Scan(&m.To, &m.Type, &m.ParentID, &m.Body, &workerTask, &m.At); err != nil {
			return nil, err
		}
		if workerTask.Valid {
			m.WorkerTask = &workerTask.Bool
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ObsoleteCheckWhere matches a check notice that no longer asks the current
// question. ownerBlocked is the session store's expression for a session that
// waits for its owner, over the session id column.
func ObsoleteCheckWhere(ownerBlocked string) string {
	return fmt.Sprintf(`sender='agent-net' AND state IN ('stored','dispatched') AND
 (idem_key GLOB 'check:*' AND (NOT EXISTS (
   SELECT 1 FROM sessions c WHERE c.id=messages.recipient AND c.check_waiting=1
   AND messages.idem_key='check:' || c.id || ':' || c.check_day || ':' || c.check_day_count)
   OR `+ownerBlocked+`))`, "messages.recipient")
}

// CheckExists says whether any message matches a WHERE clause built at run
// time.
func CheckExists(q DBTX, where string) (bool, error) {
	var found bool
	err := q.QueryRowContext(context.Background(), `SELECT EXISTS(SELECT 1 FROM messages WHERE `+where+`)`).Scan(&found)
	return found, err
}

// RetireObsoleteChecks expires the check notices the WHERE clause matches.
func RetireObsoleteChecks(q DBTX, where string) (int64, error) {
	res, err := q.ExecContext(context.Background(), `UPDATE messages SET state='expired' WHERE `+where)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ExpireDueSQL lists the messages that are due to expire. The failed branch
// starts from delivery_retries, which holds only the few messages waiting for a
// retry, so no branch scans messages; the plan test explains this text.
const ExpireDueSQL = `SELECT id FROM messages WHERE state IN ('stored','dispatched','held','held_by_session') AND expires_at <= ? AND NOT EXISTS (SELECT 1 FROM sessions r WHERE r.id=messages.recipient AND r.harness='bot' AND messages.state='stored')
		UNION
		SELECT m.id FROM delivery_retries r CROSS JOIN messages m ON m.id=r.message_id WHERE m.state='failed' AND m.expires_at <= ?`

// ExpireDue lists the ids that are due to expire.
func ExpireDue(q DBTX, now int64) ([]string, error) {
	return idsOf(q, ExpireDueSQL, now, now)
}

// Statements the plan test explains. Each must search by key and never scan
// messages (audit P6). sqlc would need the planner hint and the shared state
// lists copied, so they are here.
const (
	// +state keeps the state filter out of index choice. Without it the planner
	// prefers messages_state, which reads every delivered message, over the
	// batch or id lookup that the statement is written for.
	SQLReplyBatch  = `UPDATE messages SET state=? WHERE batch_id=? AND batch_id<>'' AND held_for_busy=0 AND +state IN ('stored','dispatched','delivered','held_by_session')`
	SQLHoldCarried = `WITH RECURSIVE carried(id) AS (
			SELECT ?
			UNION
			SELECT m.id FROM messages m JOIN carried c ON m.batch_id=c.id WHERE m.batch_id<>''
		) UPDATE messages SET state=? WHERE id IN (SELECT id FROM carried) AND +state IN ('stored','dispatched','delivered')`
	SQLHoldPlain   = `UPDATE messages SET state=? WHERE id=? AND state IN ('stored','dispatched','delivered')`
	SQLHoldRetries = `DELETE FROM delivery_retries WHERE message_id IN (
			WITH RECURSIVE carried(id) AS (SELECT ? UNION SELECT m.id FROM messages m JOIN carried c ON m.batch_id=c.id WHERE m.batch_id<>'')
			SELECT id FROM carried)`
	SQLReleaseCarried = `WITH RECURSIVE carried(id) AS (
			SELECT id FROM messages WHERE batch_id=? AND batch_id<>''
			UNION
			SELECT m.id FROM messages m JOIN carried c ON m.batch_id=c.id WHERE m.batch_id<>''
		) UPDATE messages SET state=? WHERE id IN (SELECT id FROM carried) AND +state=?`
	SQLReleaseRetries = `DELETE FROM delivery_retries WHERE message_id IN (
			WITH RECURSIVE carried(id) AS (SELECT ? UNION SELECT id FROM messages WHERE batch_id=? AND batch_id<>''
				UNION SELECT m.id FROM messages m JOIN carried c ON m.batch_id=c.id WHERE m.batch_id<>'')
			SELECT id FROM carried)`
	SQLReportCarried = `WITH RECURSIVE carried(id) AS (
					SELECT id FROM messages WHERE batch_id=? AND batch_id<>''
					UNION
					SELECT m.id FROM messages m JOIN carried c ON m.batch_id=c.id WHERE m.batch_id<>''
				) UPDATE messages SET state=? WHERE id IN (SELECT id FROM carried) AND +state IN ('stored','dispatched','failed')`
	SQLExpireHeldNoteCarried = `INSERT INTO deliveries (message_id, state, detail, at)
				SELECT m.id, ?, ?, ? FROM messages m
				WHERE (m.id = ? OR (m.batch_id = ? AND m.batch_id <> '')) AND +m.state = ?
					AND NOT EXISTS (SELECT 1 FROM deliveries d WHERE d.message_id = m.id AND d.state = ?)`
	SQLExpireOriginals = `UPDATE messages SET state='expired' WHERE batch_id=? AND batch_id<>'' AND +state IN ('stored','dispatched','failed','held_by_session')`
)

// ReplyBatch answers every original of the batch with the state of its reply.
func ReplyBatch(q DBTX, state, parentID string) error {
	_, err := q.ExecContext(context.Background(), SQLReplyBatch, state, parentID)
	return err
}

// HoldCarried holds a batch. It walks the batch's originals, one level of
// batch_id at a time.
func HoldCarried(q DBTX, id, state string) (int64, error) {
	res, err := q.ExecContext(context.Background(), SQLHoldCarried, id, state)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// HoldPlain holds one message.
func HoldPlain(q DBTX, state, id string) (int64, error) {
	res, err := q.ExecContext(context.Background(), SQLHoldPlain, state, id)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// HoldRetries drops the retries of a held batch.
func HoldRetries(q DBTX, id string) error {
	_, err := q.ExecContext(context.Background(), SQLHoldRetries, id)
	return err
}

// ReleaseCarried releases every original of a held batch.
func ReleaseCarried(q DBTX, id, state, fromState string) error {
	_, err := q.ExecContext(context.Background(), SQLReleaseCarried, id, state, fromState)
	return err
}

// ReleaseRetries drops the retries of a released batch.
func ReleaseRetries(q DBTX, id string) error {
	_, err := q.ExecContext(context.Background(), SQLReleaseRetries, id, id)
	return err
}

// ReportCarried reports for every original of a batch.
func ReportCarried(q DBTX, id, state string) error {
	_, err := q.ExecContext(context.Background(), SQLReportCarried, id, state)
	return err
}

// ExpireHeldNoteCarried writes the expiry note of a held batch: one row per
// original that has none for the expired state yet.
func ExpireHeldNoteCarried(q DBTX, state, detail string, at int64, id, batchID, fromState, existingState string) error {
	_, err := q.ExecContext(context.Background(), SQLExpireHeldNoteCarried, state, detail, at, id, batchID, fromState, existingState)
	return err
}

// ExpireOriginals expires every original of an expired batch.
func ExpireOriginals(q DBTX, id string) error {
	_, err := q.ExecContext(context.Background(), SQLExpireOriginals, id)
	return err
}

// PruneDeliveries deletes the delivery rows older than cut, and the rows of the
// messages older than it. sqlc reads created_at as ambiguous inside this
// DELETE, and the text is unchanged, so it is here.
func PruneDeliveries(q DBTX, cut int64) (int64, error) {
	res, err := q.ExecContext(context.Background(), `DELETE FROM deliveries WHERE at < ? OR message_id IN (SELECT id FROM messages WHERE created_at < ?)`, cut, cut)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PruneMessages deletes the messages older than cut, except the stored
// messages of a bot session.
func PruneMessages(q DBTX, cut int64) (int64, error) {
	res, err := q.ExecContext(context.Background(), `DELETE FROM messages WHERE created_at < ? AND NOT EXISTS (SELECT 1 FROM sessions r WHERE r.id=messages.recipient AND r.harness='bot' AND messages.state='stored')`, cut)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// StoredByKeyPrefix lists the stored messages whose idempotency key starts with
// prefix. It reads through SelectSQL using messages_stored_idem_key so empty
// checks seek the partial index instead of walking messages_state. A row that
// does not scan is left out, so one bad row does not hold back the rest.
func StoredByKeyPrefix(q rowsQuerier, prefix string) ([]protocol.Message, error) {
	sel := strings.Replace(SelectSQL, "FROM messages m ", "FROM messages m INDEXED BY messages_stored_idem_key ", 1)
	rows, err := q.Query(sel+` WHERE m.state='stored' AND m.idem_key GLOB ?`, prefix+"*")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []protocol.Message
	for rows.Next() {
		if m, err := ScanMessage(rows); err == nil {
			out = append(out, m)
		}
	}
	return out, rows.Err()
}

// PendingRequest is one row of PendingQuery. Waiting says the sender has done
// nothing since it asked.
type PendingRequest struct {
	ID, From, To     string
	At               int64
	FromName, ToName string
	Waiting          bool
}

// PendingRequests runs PendingQuery. args fill its two time bounds and then the
// scope.
func PendingRequests(q rowsQuerier, scope string, args ...any) ([]PendingRequest, error) {
	rows, err := q.Query(PendingQuery(scope), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingRequest
	for rows.Next() {
		var r PendingRequest
		if err := rows.Scan(&r.ID, &r.From, &r.To, &r.At, &r.FromName, &r.ToName, &r.Waiting); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Execer is a caller that runs one statement: a store, a transaction or a
// narrow writer.
type Execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// RowQueryer is a caller that reads one row.
type RowQueryer interface {
	QueryRow(query string, args ...any) *sql.Row
}

// The redirects below run on a store that offers only Exec or QueryRow, so
// sqlc cannot take them and they are written by hand.

// RedirectUndelivered moves message id from recipient from to recipient to, when
// the message is still undelivered to from. It returns the rows moved.
func RedirectUndelivered(q Execer, id, from, to string) (int64, error) {
	res, err := q.Exec(`UPDATE messages SET recipient=? WHERE id=? AND recipient=? AND state IN ('held','stored','dispatched','failed')`, to, id, from)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RedirectUndeliveredWithNote is RedirectUndelivered that also stores the note
// the recipient sees about the move.
func RedirectUndeliveredWithNote(q Execer, id, from, to, note string) (int64, error) {
	res, err := q.Exec(`UPDATE messages SET recipient=?, redirect_note=? WHERE id=? AND recipient=? AND state IN ('held','stored','dispatched','failed')`, to, note, id, from)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RedirectState reads where message id is addressed, and whether a redirect note
// was stored with it. It returns sql.ErrNoRows for an unknown message.
func RedirectState(q RowQueryer, id string) (recipient string, redirected bool, err error) {
	err = q.QueryRow(`SELECT recipient, redirect_note<>'' FROM messages WHERE id=?`, id).Scan(&recipient, &redirected)
	return recipient, redirected, err
}

// RedirectNote is the stored redirect note of message id. It returns
// sql.ErrNoRows for an unknown message.
func RedirectNote(q RowQueryer, id string) (string, error) {
	var note string
	err := q.QueryRow(`SELECT redirect_note FROM messages WHERE id=?`, id).Scan(&note)
	return note, err
}
