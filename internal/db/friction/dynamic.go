package friction

import (
	"database/sql"

	"github.com/niparis/agent-net/internal/protocol"
)

// The reads of the friction table whose WHERE clause the caller builds at run
// time. sqlc cannot type them, so they are written by hand (decision 0233).
// Each clause is over the table alias f.

// Querier is a store or a transaction that reads several rows.
type Querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// pageCols are the columns a page returns, in the order Page scans them.
const pageCols = "f.id,f.project,f.session,f.change_id,f.harness,f.model,f.area,f.text,f.created_at," +
	"f.status,f.status_by,f.status_at,f.status_link,f.status_note"

// PageSQL is the statement of Page. The plan test explains this text.
func PageSQL(where string) string {
	return `SELECT ` + pageCols + " FROM friction f" + where + ` ORDER BY f.id DESC LIMIT ?`
}

// Page reads up to limit reports, newest first, and says whether more follow.
// Text is as stored and Group is not set.
func Page(q Querier, where string, args []any, limit int) ([]protocol.FrictionView, bool, error) {
	// One row more than the page tells whether another page follows.
	rows, err := q.Query(PageSQL(where), append(args[:len(args):len(args)], limit+1)...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var out []protocol.FrictionView
	more := false
	for rows.Next() {
		if len(out) == limit {
			more = true
			break
		}
		var v protocol.FrictionView
		if err := rows.Scan(&v.ID, &v.Project, &v.Session, &v.Change, &v.Harness, &v.Model, &v.Area, &v.Text, &v.CreatedAt,
			&v.Status, &v.ChangedBy, &v.ChangedAt, &v.Link, &v.Note); err != nil {
			return nil, false, err
		}
		out = append(out, v)
	}
	return out, more, rows.Err()
}

// Counts counts the reports of each project. status is the status the clause
// already fixes, or empty: a fixed status decides unread from the count without
// a check of each row.
func Counts(q Querier, where string, args []any, status string) ([]protocol.FrictionProjectCount, error) {
	unreadExpr := `SUM(CASE WHEN f.status='new' THEN 1 ELSE 0 END)`
	if status == protocol.FrictionNew {
		unreadExpr = `COUNT(*)`
	} else if status != "" {
		unreadExpr = `0`
	}
	rows, err := q.Query(`SELECT f.project,COUNT(*),`+unreadExpr+` FROM friction f`+where+` GROUP BY f.project`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []protocol.FrictionProjectCount
	for rows.Next() {
		var c protocol.FrictionProjectCount
		if err := rows.Scan(&c.Project, &c.Count, &c.Unread); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// IDs returns the ids of the reports the clause holds, oldest first.
func IDs(q Querier, where string, args []any) ([]int64, error) {
	rows, err := q.Query(`SELECT f.id FROM friction f`+where+` ORDER BY f.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// IDsMatching returns the ids of the reports the clause holds whose area and
// text match, oldest first. The texts are not kept.
func IDsMatching(q Querier, where string, args []any, match func(area, text string) bool) ([]int64, error) {
	rows, err := q.Query(`SELECT f.id,f.area,f.text FROM friction f`+where+` ORDER BY f.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		var area, text string
		if err := rows.Scan(&id, &area, &text); err != nil {
			return nil, err
		}
		if match(area, text) {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}
