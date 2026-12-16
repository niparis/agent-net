package sessions

import (
	dborg "github.com/niparis/agent-net/internal/db/org"
	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	dbsettings "github.com/niparis/agent-net/internal/db/settings"
	"github.com/niparis/agent-net/internal/protocol"
)

// ctoSessionKey is the gateway_state row that names the CTO's network session.
const ctoSessionKey = "cto_session"

// CTOSessionID returns the registered CTO network session, or "" when the
// owner has not started the CTO yet.
func (s *Store) CTOSessionID() (string, error) { return CTOSessionQ(s.db) }

// CTOSessionQ is CTOSessionID inside db, which may be a transaction.
func CTOSessionQ(q AskDB) (string, error) { return dbsettings.CTOSessionID(q) }

// RegisterCTOSession moves the one network identity to the owner's current
// machine. Native harness conversations do not determine its identity.
func (s *Store) RegisterCTOSession(node string) (string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	id, err := dbsettings.CTOSessionID(tx)
	if err != nil {
		return "", err
	}
	if id == "" {
		id = protocol.NewID("s")
	}
	if err = dbsessions.On(tx).MoveCTOSession(stmtCtx, dbsessions.MoveCTOSessionParams{NodeID: node, ID: id}); err != nil {
		return "", err
	}
	id, _, err = s.upsertSessionTx(tx, node, protocol.SessionInfo{SessionID: id, Harness: "cto", NativeID: "cto", Name: "CTO", Status: "idle", Delivery: "cto"}, true)
	if err != nil {
		return "", err
	}
	if err = dborg.PutState(tx, ctoSessionKey, id, s.now().UnixNano()); err != nil {
		return "", err
	}
	if err = dbsessions.On(tx).ResetCTOProfile(stmtCtx, id); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	// The agents list leaves the CTO out of its repo counts and the network map
	// shows its node. A move to another machine changes neither the session's
	// graph columns nor the map's own tables.
	s.bumpStateTopics(protocol.TopicAgents, protocol.TopicGraph)
	return id, nil
}

// RoleNetwork reads which role sessions exist, for setup to tell a new
// network from one that already has a CTO or a merger.
func (s *Store) RoleNetwork() (protocol.RoleNetwork, error) {
	var out protocol.RoleNetwork
	var err error
	if out.CTOSession, err = s.CTOSessionID(); err != nil {
		return out, err
	}
	out.Mergers, err = dborg.RegisteredMergers(s.db)
	return out, err
}

// SetCTOPresence records the CTO's runtime state. Only the host of the
// registered CTO can report it.
func (s *Store) SetCTOPresence(nodeID, sessionID, status string) error {
	return dbsessions.On(s.db).SetCTOPresence(stmtCtx, dbsessions.SetCTOPresenceParams{Status: status, LastSeen: s.now().UnixNano(), ID: sessionID, NodeID: nodeID})
}
