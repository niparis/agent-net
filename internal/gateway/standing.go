package gateway

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The standing_orders table holds the gateway notes (decision 0158) and the
// answer rows. The owner's orders and rules were removed with migration 273;
// the table kept its old name.

// StandingNotes lists the gateway notes, newest first, with the stale flag.
func (s *Store) StandingNotes() ([]protocol.StandingOrder, error) {
	rows, err := s.db.Query(`SELECT ` + noteColumns + ` FROM standing_orders WHERE name<>'' ORDER BY saved_at DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []protocol.StandingOrder{}
	now := time.Now()
	for rows.Next() {
		o, err := scanNote(rows)
		if err != nil {
			return nil, err
		}
		o.Stale = noteStale(o, now)
		out = append(out, o)
	}
	return out, rows.Err()
}

// SaveStandingOrder puts back a removed note with its old ID, time and
// source. It is the undo of a removal.
func (s *Store) SaveStandingOrder(q protocol.StandingOrdersRequest) (protocol.StandingOrder, error) {
	if q.Restore == nil {
		return protocol.StandingOrder{}, errors.New("only a removed note can be put back")
	}
	o := *q.Restore
	text, err := protocol.CleanStandingText(o.Text)
	if err != nil {
		return o, err
	}
	o.Text = text
	// Only the undo of a removed note keeps the agent source.
	if o.Source != protocol.StandingSourceCTO && o.Source != protocol.StandingSourceAgent {
		o.Source = protocol.StandingSourceOwner
	}
	if o.Scope == "" {
		o.Scope = protocol.NoteScopeOwner
	}
	tags, _ := json.Marshal(o.Tags)
	_, err = s.db.Exec(`INSERT INTO standing_orders(id,text,saved_at,source,tags,pinned,updated_at,kind,area,ref,scope,scope_ref,name,description,used_at,uses) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET text=excluded.text,saved_at=excluded.saved_at,source=excluded.source,tags=excluded.tags,pinned=excluded.pinned,updated_at=excluded.updated_at,kind=excluded.kind,area=excluded.area,ref=excluded.ref,scope=excluded.scope,scope_ref=excluded.scope_ref,name=excluded.name,description=excluded.description,used_at=excluded.used_at,uses=excluded.uses`,
		o.ID, o.Text, o.SavedAt, o.Source, string(tags), o.Pinned, o.UpdatedAt, o.Kind, o.Area, o.Ref, o.Scope, o.ScopeRef, o.Name, o.Description, o.UsedAt, o.Uses)
	return o, err
}

// RemoveStandingOrder deletes one note and returns it.
func (s *Store) RemoveStandingOrder(id string) (*protocol.StandingOrder, error) {
	o, err := scanNote(s.db.QueryRow(`SELECT `+noteColumns+` FROM standing_orders WHERE id=?`, id))
	if err != nil {
		return nil, errors.New("no standing order " + id)
	}
	if _, err := s.db.Exec(`DELETE FROM standing_orders WHERE id=?`, id); err != nil {
		return nil, err
	}
	return &o, nil
}

func (s *Store) StandingOrderHistory(id string) ([]protocol.StandingOrder, error) {
	rows, err := s.db.Query(`SELECT order_id,text,tags,changed_at,kind,area,ref FROM standing_order_history WHERE order_id=? ORDER BY rowid`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []protocol.StandingOrder{}
	for rows.Next() {
		var o protocol.StandingOrder
		var tags string
		if err := rows.Scan(&o.ID, &o.Text, &tags, &o.UpdatedAt, &o.Kind, &o.Area, &o.Ref); err != nil {
			return nil, err
		}
		json.Unmarshal([]byte(tags), &o.Tags)
		out = append(out, o)
	}
	return out, rows.Err()
}
