package transfer

import "github.com/niparis/agent-net/internal/db"

// On returns the statements of queries.sql over h: a *db.DB, a *sql.Tx, or one
// of the narrower handles the gateway and the transfer service pass around.
// See db.On.
func On(h any) *Queries { return New(db.On(h)) }
