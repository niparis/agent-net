package sessions

import (
	"database/sql"
	"errors"

	dbdelivery "github.com/niparis/agent-net/internal/db/delivery"
	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
)

// The caller of a worker is the session its record names as owner, or the
// session that replaced it (LiveSession follows replaced_by). Only the caller
// stands for its worker while it is live. While it is gone, a live session of
// the caller's Agent stands for it. This is decision 0250, and the worker form
// of decision 0148's rule for a caller's delivery steps. Its liveness and Agent
// checks are the ones the steps use (dbdelivery.AgentLiveSession).

// WorkerCallerStands says whether session may act for the caller of a worker
// whose record names owner: continue the worker, or start it again with a
// message. The recorded owner always stands for its own worker, as it did
// before, even when it is gone. An owner the gateway does not know stands only
// for itself.
func WorkerCallerStands(q RowQueryer, owner, session string) (bool, error) {
	if session == "" {
		return false, nil
	}
	role, ok, err := readCallerRole(q, owner)
	if err != nil {
		return false, err
	}
	if !ok {
		return session == owner, nil
	}
	if session == role.holder {
		return true, nil
	}
	if role.online || role.agent == "" {
		return false, nil
	}
	return dbdelivery.AgentLiveSession(q, role.agent, session)
}

// WorkerCallerLive says whether any session stands for the caller of a worker
// whose record names owner. The machine asks it before it ends a worker for its
// owner's absence: a worker whose caller is gone, but whose Agent has a live
// session, keeps running.
func WorkerCallerLive(q RowQueryer, owner string) (bool, error) {
	role, ok, err := readCallerRole(q, owner)
	if err != nil || !ok {
		return false, err
	}
	if role.online {
		return true, nil
	}
	if role.agent == "" {
		return false, nil
	}
	return dbdelivery.AgentLiveSession(q, role.agent, "")
}

// callerRole is the session that holds the caller role of a worker now.
type callerRole struct {
	holder string // the recorded owner, or the session that replaced it
	online bool   // holder is online
	agent  string // the Agent of holder, "" when it has none
}

// readCallerRole follows the replacement chain from owner to the session that
// holds the caller role. ok is false when owner is unknown.
func readCallerRole(q RowQueryer, owner string) (callerRole, bool, error) {
	holder, ok, err := LiveSession(q, owner)
	if err != nil || !ok {
		return callerRole{}, false, err
	}
	row, err := dbsessions.On(q).ReplacedState(stmtCtx, holder)
	if errors.Is(err, sql.ErrNoRows) {
		return callerRole{holder: holder}, true, nil
	}
	if err != nil {
		return callerRole{}, false, err
	}
	return callerRole{holder: holder, online: row.Online != 0, agent: row.AgentID}, true, nil
}

// WorkerCallerStands is WorkerCallerStands on the store's database.
func (s *Store) WorkerCallerStands(owner, session string) (bool, error) {
	return WorkerCallerStands(s.db, owner, session)
}

// WorkerCallerLive is WorkerCallerLive on the store's database.
func (s *Store) WorkerCallerLive(owner string) (bool, error) {
	return WorkerCallerLive(s.db, owner)
}

// MoveWorkerCaller records session as the owner of one worker. The gateway calls
// it when a session that stands for the caller starts the worker again. Other
// workers of the old caller keep their record, and so does any hand-back
// message: only a replace moves those.
func (s *Store) MoveWorkerCaller(session, owner string) error {
	return dbsessions.On(s.db).MoveWorkerCallerOf(stmtCtx, dbsessions.MoveWorkerCallerOfParams{NewOwner: owner, Session: session})
}
