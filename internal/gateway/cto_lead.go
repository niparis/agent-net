package gateway

import (
	"database/sql"
)

// A session whose lead is the CTO may start a request with the CTO (decision
// 0205). Everyone else only replies.
//
// ctoMayAskQ says whether a session may start a request with the CTO
// (decision 0205): its lead in the Sessions tree is the CTO session and it is
// not a worker. A session in no Repo, with or without an Agent, sits under the CTO and may ask. It returns the
// session's Agent, or the session itself when it has none.
func ctoMayAskQ(q leadDB, session string) (string, bool, error) {
	i, ok, err := sessionLeadInfoQ(q, session)
	if err == nil && !ok {
		err = sql.ErrNoRows
	}
	// A worker reports to its caller through its hand-back, never by a new
	// request, even when the CTO started it.
	if err != nil || i.IsWorker {
		return "", false, err
	}
	key := i.Agent
	if key == "" {
		key = session
	}
	return key, i.CTO != "" && i.Lead == i.CTO, nil
}
