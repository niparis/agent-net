// Package apps is a fixture for a package under internal/db. The raw SQL check
// does not apply to it, so it has no want comments.
package apps

import (
	"context"
	"database/sql"
)

func run(ctx context.Context) error {
	d, err := sql.Open("sqlite", "db.sqlite")
	if err != nil {
		return err
	}
	_, err = d.ExecContext(ctx, "SELECT 1")
	return err
}
