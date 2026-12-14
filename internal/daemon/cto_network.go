package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// ctoSessionID is kept in memory: the screens ask on every poll, and the
// database has one connection. storeCTOSessionID is the only writer.
func (d *Daemon) ctoSessionID() string {
	if id := d.ctoID.Load(); id != nil {
		return *id
	}
	if d.st == nil || d.st.db == nil {
		return ""
	}
	var id string
	err := d.st.db.QueryRow(`SELECT session_id FROM cto_network WHERE id=1`).Scan(&id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	// A save that ran during the read keeps its newer value.
	d.ctoID.CompareAndSwap(nil, &id)
	return id
}

func (d *Daemon) storeCTOSessionID(id string) error {
	if _, err := d.st.db.Exec(`INSERT INTO cto_network(id,session_id) VALUES(1,?) ON CONFLICT(id) DO UPDATE SET session_id=excluded.session_id`, id); err != nil {
		return err
	}
	d.ctoID.Store(&id)
	return nil
}

// Called when the owner starts a CTO turn, or a process-verified private CTO
// tool restores a missing network identity. Peer messages never register it.
// The gateway, not a native conversation or the owner's chosen title, owns ID.
func (d *Daemon) registerCTOSession(ctx context.Context) error {
	return d.saveCTONetwork(ctx, "cto.session.register")
}

func (d *Daemon) restoreCTOSession(ctx context.Context) error {
	return d.saveCTONetwork(ctx, "cto.session.restore")
}

func (d *Daemon) saveCTONetwork(ctx context.Context, method string) error {
	raw, err := d.call(ctx, method, map[string]string{"owner": d.ownerSessionID()})
	if err != nil {
		return err
	}
	var result struct {
		SessionID string `json:"session_id"`
	}
	if json.Unmarshal(raw, &result) != nil || result.SessionID == "" {
		return errors.New("gateway did not register the CTO network session")
	}
	before := d.ctoSessionID()
	if err = d.storeCTOSessionID(result.SessionID); err != nil {
		return err
	}
	// The conversations made before the CTO had this ID, or under an earlier
	// one, belong to it now (decision 0171).
	return d.rekeyCTOConversations(result.SessionID, before)
}
