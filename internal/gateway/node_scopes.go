package gateway

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

// SetScope adds a scope or changes its note, and returns the stored row.
func (s *Store) SetScope(q protocol.ScopeSetRequest, actor string, validate bool) (protocol.Scope, error) {
	note := strings.TrimSpace(q.Note)
	return s.writeScope(q, &note, actor, validate)
}

// RemoveScope removes a scope and returns the row it removed.
func (s *Store) RemoveScope(q protocol.ScopeSetRequest, actor string, validate bool) (protocol.Scope, error) {
	return s.writeScope(q, nil, actor, validate)
}

func (s *Store) writeScope(q protocol.ScopeSetRequest, note *string, actor string, validate bool) (protocol.Scope, error) {
	if err := s.requireGraphRefs(); err != nil {
		return protocol.Scope{}, err
	}
	if !actorAllowed(actor, "rule") {
		return protocol.Scope{}, reject("only the owner may change scopes")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return protocol.Scope{}, err
	}
	defer tx.Rollback()
	if err := validateScopeTx(tx, q.Node, q.Kind, q.Over); err != nil {
		return protocol.Scope{}, err
	}
	old, err := scopeRowTx(tx, q.Node, q.Kind, q.Over)
	if err != nil {
		return protocol.Scope{}, err
	}
	var want *protocol.Scope
	if note != nil {
		want = &protocol.Scope{Node: q.Node, Kind: q.Kind, Over: q.Over, Note: *note}
	} else if old == nil {
		return protocol.Scope{}, reject("%s has no %s scope over %s", q.Node, q.Kind, q.Over)
	}
	row, err := writeScopeTx(tx, old, want, actor, s.now().UnixNano())
	if err != nil || validate {
		return row, err
	}
	// A scope decides what a session may do without asking, so the daemons
	// drop the policy they cached and a removed scope stops allowing at once.
	return row, s.charterWrote(tx.Commit())
}

// validateScopeTx checks the node, the kind and the over target. It is the
// only refusal scopes have.
func validateScopeTx(tx *sql.Tx, node, kind, over string) error {
	if !protocol.ValidScopeKind(kind) {
		return reject("unknown scope kind %q; kinds are %s", kind, strings.Join(protocol.ScopeKinds, ", "))
	}
	var ok bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM agents WHERE id=? AND tombstone=0)`, node).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return reject("unknown agent %q", node)
	}
	target, id, err := protocol.ParseScopeOver(over)
	if err != nil {
		return reject("%v", err)
	}
	switch target {
	case "team":
		err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM teams WHERE id=? AND active=1)`, id).Scan(&ok)
	case "repo":
		var rs repoSchema
		if rs, err = repoSchemaOf(tx); err != nil {
			return err
		}
		err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM repos WHERE id=? AND `+rs.live()+`)`, id).Scan(&ok)
	case "agent":
		err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM agents WHERE id=? AND tombstone=0)`, id).Scan(&ok)
	}
	if err != nil {
		return err
	}
	if !ok {
		return reject("unknown %s %q in over", target, id)
	}
	return nil
}

func scopeRowTx(tx *sql.Tx, node, kind, over string) (*protocol.Scope, error) {
	row := protocol.Scope{Node: node, Kind: kind, Over: over}
	err := tx.QueryRow(`SELECT note,set_by,set_at FROM node_scopes WHERE node=? AND kind=? AND over_ref=?`, node, kind, over).Scan(&row.Note, &row.SetBy, &row.SetAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// scopeValue is the history form of a scope: its JSON without the audit
// fields, or "" when there is none.
func scopeValue(row *protocol.Scope) string {
	if row == nil {
		return ""
	}
	b, _ := json.Marshal(protocol.Scope{Node: row.Node, Kind: row.Kind, Over: row.Over, Note: row.Note})
	return string(b)
}

// writeScopeTx moves a scope from old to want (nil removes it) and records the
// change in graph_history, so graph_undo reverses it. It returns the stored row,
// or the removed one.
func writeScopeTx(tx *sql.Tx, old, want *protocol.Scope, actor string, now int64) (protocol.Scope, error) {
	ref := want
	if ref == nil {
		ref = old
	}
	oldValue := scopeValue(old)
	if want == nil {
		if _, err := tx.Exec(`DELETE FROM node_scopes WHERE node=? AND kind=? AND over_ref=?`, ref.Node, ref.Kind, ref.Over); err != nil {
			return protocol.Scope{}, err
		}
	} else {
		if old != nil && old.Note == want.Note {
			return *old, nil
		}
		want.SetBy, want.SetAt = actor, now
		if _, err := tx.Exec(`INSERT INTO node_scopes(node,kind,over_ref,note,set_by,set_at) VALUES(?,?,?,?,?,?)
 ON CONFLICT(node,kind,over_ref) DO UPDATE SET note=excluded.note,set_by=excluded.set_by,set_at=excluded.set_at`,
			want.Node, want.Kind, want.Over, want.Note, actor, now); err != nil {
			return protocol.Scope{}, err
		}
	}
	newValue := scopeValue(want)
	if err := graphRecord(tx, "scope", ref.Node, ref.Kind+" "+ref.Over, oldValue, newValue, actor, now); err != nil {
		return protocol.Scope{}, err
	}
	return *ref, nil
}

// undoScopeTx restores the scope a graph_history row changed. It refuses when
// the scope changed since that row.
func undoScopeTx(tx *sql.Tx, node, attr, old, value, actor string, now int64) error {
	if !actorAllowed(actor, "rule") {
		return reject("only the owner may change scopes")
	}
	kind, over, ok := strings.Cut(attr, " ")
	if !ok {
		return reject("invalid scope history")
	}
	current, err := scopeRowTx(tx, node, kind, over)
	if err != nil {
		return err
	}
	if scopeValue(current) != value {
		return reject("scope changed since that history entry")
	}
	var want *protocol.Scope
	if old != "" {
		want = new(protocol.Scope)
		if err := json.Unmarshal([]byte(old), want); err != nil {
			return err
		}
		if err := validateScopeTx(tx, node, kind, over); err != nil {
			return err
		}
	}
	_, err = writeScopeTx(tx, current, want, actor, now)
	return err
}

// NodeScopes returns the scopes of one node.
func (s *Store) NodeScopes(node string) ([]protocol.Scope, error) {
	return s.scopes(`WHERE node=?`, node)
}

// AllScopes returns the scopes of every node.
func (s *Store) AllScopes() ([]protocol.Scope, error) {
	return s.scopes(``)
}

// ScopesWithRepos returns the scopes of one node and, for each team or agent
// scope, the repos it covers: the repos of a team (listed as members, or owned
// by member agents) and the repos an agent owns or leads. The daemon matches a
// folder's repo against them without reading the graph. One indexed query for
// the scopes, and one more per team or agent scope, which is rare.
func (s *Store) ScopesWithRepos(node string) ([]protocol.Scope, map[string][]string, error) {
	scopes, err := s.NodeScopes(node)
	if err != nil || len(scopes) == 0 {
		return nil, nil, err
	}
	repos := map[string][]string{}
	for _, sc := range scopes {
		kind, id, err := protocol.ParseScopeOver(sc.Over)
		if err != nil || repos[sc.Over] != nil {
			continue
		}
		var query string
		var args []any
		switch kind {
		case "team":
			query = `SELECT id FROM repos WHERE team_id=?
 UNION SELECT r.id FROM repos r JOIN agents a ON a.id=r.lead_agent_id WHERE a.team_id=?`
			args = []any{id, id}
		case "agent":
			rs, err := s.repoLayout()
			if err != nil {
				return nil, nil, err
			}
			if rs.unified {
				query = `SELECT id FROM repos WHERE lead_agent_id=?`
				args = []any{id}
			} else {
				query = `SELECT id FROM repos WHERE owner_agent_id=? UNION ` + rs.explicitLeads()
				args = []any{id, id}
			}
		default:
			continue
		}
		rows, err := s.db.Query(query, args...)
		if err != nil {
			return nil, nil, err
		}
		list := []string{}
		for rows.Next() {
			var repo string
			if err := rows.Scan(&repo); err != nil {
				rows.Close()
				return nil, nil, err
			}
			list = append(list, repo)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, nil, err
		}
		repos[sc.Over] = list
	}
	return scopes, repos, nil
}

func (s *Store) scopes(where string, args ...any) ([]protocol.Scope, error) {
	rows, err := s.db.Query(`SELECT node,kind,over_ref,note,set_by,set_at FROM node_scopes `+where+` ORDER BY node,kind,over_ref`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []protocol.Scope{}
	for rows.Next() {
		var row protocol.Scope
		if err := rows.Scan(&row.Node, &row.Kind, &row.Over, &row.Note, &row.SetBy, &row.SetAt); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
