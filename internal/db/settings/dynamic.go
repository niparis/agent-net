package settings

import (
	"context"
	"database/sql"
	"errors"
)

// RowQueryer is a caller that reads one row. The org package passes the gateway
// a querier with no ExecContext, so sqlc's DBTX cannot take it.
type RowQueryer interface {
	QueryRow(query string, args ...any) *sql.Row
}

// GatewayStateValue returns the stored value of key in gateway_state. It returns
// sql.ErrNoRows when the key is not set.
func GatewayStateValue(q RowQueryer, key string) (string, error) {
	var v string
	err := q.QueryRow(`SELECT value FROM gateway_state WHERE key=?`, key).Scan(&v)
	return v, err
}

// RepoLeadsBy maps each repo that has a lead to the lead's agent. lead is the
// caller's expression for the lead of repos.id on this store's layout, because
// the columns differ between stores that have not folded yet. The statement is
// built at run time, so sqlc cannot type it.
func RepoLeadsBy(ctx context.Context, q DBTX, lead string) (map[string]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, `+lead+` FROM repos WHERE `+lead+`<>'' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var repo, agent string
		if err := rows.Scan(&repo, &agent); err != nil {
			return nil, err
		}
		out[repo] = agent
	}
	return out, rows.Err()
}

// CTOSessionID returns the registered CTO session, or "" when there is none.
func CTOSessionID(q RowQueryer) (string, error) {
	id, err := GatewayStateValue(q, "cto_session")
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}
