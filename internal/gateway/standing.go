package gateway

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/niparis/agent-net/internal/protocol"
)

// StandingOrders lists the owner's standing orders and rules, oldest first.
func (s *Store) StandingOrders() ([]protocol.StandingOrder, error) {
	rows, err := s.db.Query(`SELECT id,text,saved_at,source,tags,pinned,updated_at,kind,area,ref FROM standing_orders WHERE kind IN ('order','rule') AND voided_at=0 ORDER BY saved_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []protocol.StandingOrder{}
	for rows.Next() {
		var o protocol.StandingOrder
		var tags string
		if err := rows.Scan(&o.ID, &o.Text, &o.SavedAt, &o.Source, &tags, &o.Pinned, &o.UpdatedAt, &o.Kind, &o.Area, &o.Ref); err != nil {
			return nil, err
		}
		json.Unmarshal([]byte(tags), &o.Tags)
		out = append(out, o)
	}
	return out, rows.Err()
}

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

// SaveStandingOrder adds an order. Restore puts back a removed one with its
// old ID, time and source.
func (s *Store) SaveStandingOrder(q protocol.StandingOrdersRequest) (protocol.StandingOrder, error) {
	o := protocol.StandingOrder{
		ID: protocol.NewID("so"), SavedAt: time.Now().Unix(), Source: q.Source, Tags: q.Tags,
		Kind: firstNonEmpty(q.Kind, protocol.StandingKindOrder), Area: q.Area, Ref: q.Ref,
	}
	if q.Pinned != nil {
		o.Pinned = *q.Pinned
	}
	if q.Restore != nil {
		o = *q.Restore
	}
	if o.Kind == "" {
		o.Kind = protocol.StandingKindOrder
	}
	text, err := protocol.CleanStandingText(firstNonEmpty(o.Text, q.Text))
	if err != nil {
		return o, err
	}
	o.Text = text
	// Only the undo of a removed note keeps the agent source.
	if o.Source != protocol.StandingSourceCTO && !(q.Restore != nil && o.Source == protocol.StandingSourceAgent) {
		o.Source = protocol.StandingSourceOwner
	}
	if o.Name == "" {
		o.Scope, o.ScopeRef = protocol.NoteScopeOwner, ""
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

// RemoveStandingOrder deletes one order and returns it.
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

func (s *Store) UpdateStandingOrder(q protocol.StandingOrdersRequest) (protocol.StandingOrder, error) {
	var o protocol.StandingOrder
	var tags string
	err := s.db.QueryRow(`SELECT id,text,saved_at,source,tags,pinned,updated_at,kind,area,ref FROM standing_orders WHERE id=?`, q.ID).Scan(&o.ID, &o.Text, &o.SavedAt, &o.Source, &tags, &o.Pinned, &o.UpdatedAt, &o.Kind, &o.Area, &o.Ref)
	if err != nil {
		return protocol.StandingOrder{}, errors.New("no standing order " + q.ID)
	}
	json.Unmarshal([]byte(tags), &o.Tags)
	if q.Text != "" {
		o.Text, err = protocol.CleanStandingText(q.Text)
		if err != nil {
			return o, err
		}
	}
	if q.Tags != nil {
		o.Tags = q.Tags
	}
	if q.Pinned != nil {
		o.Pinned = *q.Pinned
	}
	if q.Kind != "" {
		o.Kind = q.Kind
	}
	if q.Area != "" {
		o.Area = q.Area
	}
	if q.Ref != "" {
		o.Ref = q.Ref
	}
	o.UpdatedAt = time.Now().Unix()
	return s.SaveStandingOrder(protocol.StandingOrdersRequest{Restore: &o})
}

func (s *Store) SearchStandingOrders(q protocol.StandingOrdersRequest) ([]protocol.StandingOrder, error) {
	if ftsMatch(q.Query) == "" {
		return []protocol.StandingOrder{}, nil
	}
	rows, err := s.db.Query(`SELECT o.id,o.text,o.saved_at,o.source,o.tags,o.pinned,o.updated_at,snippet(standing_orders_fts,0,'[',']','...',24),o.kind,o.area,o.ref
 FROM standing_orders_fts JOIN standing_orders o ON o.rowid=standing_orders_fts.rowid
 WHERE standing_orders_fts MATCH ? AND (?='' OR EXISTS(SELECT 1 FROM json_each(o.tags) WHERE value=?))
 AND (?='' OR o.source=?) AND o.saved_at>=? AND o.kind IN ('order','rule') AND o.voided_at=0 ORDER BY bm25(standing_orders_fts),o.id LIMIT 20`, ftsMatch(q.Query), q.Tag, q.Tag, q.Source, q.Source, q.SavedSince)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []protocol.StandingOrder{}
	for rows.Next() {
		var o protocol.StandingOrder
		var tags string
		if err := rows.Scan(&o.ID, &o.Text, &o.SavedAt, &o.Source, &tags, &o.Pinned, &o.UpdatedAt, &o.Snippet, &o.Kind, &o.Area, &o.Ref); err != nil {
			return nil, err
		}
		json.Unmarshal([]byte(tags), &o.Tags)
		out = append(out, o)
	}
	return out, rows.Err()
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

// ftsMatch turns a search the way a person types it into an FTS5 MATCH
// expression. Every term becomes a quoted string, so a hyphen, a colon or a
// stray quote is text and not FTS5 syntax. Terms join with AND. An upper-case
// OR between two terms stays OR, a "quoted run" stays one phrase, and a
// trailing * on a term stays a prefix match.
func ftsMatch(query string) string {
	var parts []string
	rs := []rune(query)
	for i := 0; i < len(rs); {
		if unicode.IsSpace(rs[i]) {
			i++
			continue
		}
		var term string
		quoted := rs[i] == '"'
		if quoted {
			j := i + 1
			for j < len(rs) && rs[j] != '"' {
				j++
			}
			term = string(rs[i+1 : j])
			i = j
			if i < len(rs) {
				i++
			}
		} else {
			j := i
			for j < len(rs) && !unicode.IsSpace(rs[j]) {
				j++
			}
			term = string(rs[i:j])
			i = j
		}
		prefix := false
		if quoted {
			if i < len(rs) && rs[i] == '*' {
				prefix = true
				i++
			}
		} else {
			if term == "OR" {
				parts = append(parts, "OR")
				continue
			}
			if strings.HasSuffix(term, "*") && len(term) > 1 {
				prefix = true
				term = strings.TrimRight(term, "*")
			}
		}
		if strings.TrimSpace(term) == "" {
			continue
		}
		part := `"` + strings.ReplaceAll(term, `"`, `""`) + `"`
		if prefix {
			part += "*"
		}
		parts = append(parts, part)
	}
	// An OR needs a term on both sides.
	var out []string
	for i, p := range parts {
		if p == "OR" && (len(out) == 0 || out[len(out)-1] == "OR" || i == len(parts)-1) {
			continue
		}
		out = append(out, p)
	}
	return strings.Join(out, " ")
}
