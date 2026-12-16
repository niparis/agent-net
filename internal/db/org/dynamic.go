package org

import (
	"database/sql"
	"errors"
)

// Queryer is a store that reads rows: the gateway's engine, a *sql.DB or a
// *sql.Tx.
type Queryer interface {
	QueryRow(query string, args ...any) *sql.Row
	Query(query string, args ...any) (*sql.Rows, error)
}

// RowQueryer is a caller that reads one row. The gateway passes its own narrow
// rower to these statements, so they cannot use sqlc's DBTX.
type RowQueryer interface {
	QueryRow(query string, args ...any) *sql.Row
}

// Execer is a caller that runs one statement, such as the gateway's own narrow
// writer.
type Execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// StateValue returns the value of key from gateway_state, and false when it is
// not set.
func StateValue(q RowQueryer, key string) (string, bool, error) {
	var v string
	err := q.QueryRow(`SELECT value FROM gateway_state WHERE key=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return v, err == nil, err
}

// PutState writes key to gateway_state. updatedAt is a Unix nanosecond stamp.
func PutState(q Execer, key, value string, updatedAt int64) error {
	_, err := q.Exec(`INSERT INTO gateway_state(key,value,updated_at) VALUES(?,?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`, key, value, updatedAt)
	return err
}

// SessionName returns the stored name of a session, or sql.ErrNoRows.
func SessionName(q RowQueryer, id string) (string, error) {
	var name string
	err := q.QueryRow(`SELECT COALESCE(NULLIF(s.name,''),s.id) FROM sessions s WHERE s.id=?`, id).Scan(&name)
	return name, err
}

// Pairs reads two columns into a map. The query is the caller's, so sqlc cannot
// type it.
func Pairs(q Queryer, query string, args ...any) (map[string]string, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// RepoExists tests a repo named id where live is the caller's layout predicate
// on the repos row. The predicate is built at run time from the columns the
// store has, so sqlc cannot type it.
func RepoExists(q RowQueryer, id, live string) (bool, error) {
	var ok bool
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM repos WHERE id=? AND `+live+`)`, id).Scan(&ok)
	return ok, err
}

// ReposOwnedOrLedLegacy lists the repos the agent owns or leads in the layout
// before the Repo fold, where the lead is a repo_leads row. The second half is
// the layout's own select, so sqlc cannot type the statement.
func ReposOwnedOrLedLegacy(q Queryer, agent, explicitLeads string) ([]string, error) {
	rows, err := q.Query(`SELECT id FROM repos WHERE owner_agent_id=? UNION `+explicitLeads, agent, agent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []string{}
	for rows.Next() {
		var repo string
		if err := rows.Scan(&repo); err != nil {
			return nil, err
		}
		list = append(list, repo)
	}
	return list, rows.Err()
}
