package org

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	dborg "github.com/niparis/agent-net/internal/db/org"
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
	if err := s.RequireGraphRefs(); err != nil {
		return protocol.Scope{}, err
	}
	if !ActorAllowed(actor, "rule") {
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
	ok, err := dborg.New(tx).AgentLive(context.Background(), node)
	if err != nil {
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
	case "repo":
		var rs RepoSchema
		if rs, err = RepoSchemaOf(tx); err != nil {
			return err
		}
		ok, err = dborg.RepoExists(tx, id, rs.Live())
	case "agent":
		ok, err = dborg.New(tx).AgentLive(context.Background(), id)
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
	got, err := dborg.New(tx).ScopeNote(context.Background(), dborg.ScopeNoteParams{Node: node, Kind: kind, OverRef: over})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	row.Note, row.SetBy, row.SetAt = got.Note, got.SetBy, got.SetAt
	return &row, nil
}

// writeScopeTx moves a scope from old to want (nil removes it). It returns
// the stored row, or the removed one.
func writeScopeTx(tx *sql.Tx, old, want *protocol.Scope, actor string, now int64) (protocol.Scope, error) {
	ref := want
	if ref == nil {
		ref = old
	}
	q := dborg.New(tx)
	if want == nil {
		if err := q.DeleteScope(context.Background(), dborg.DeleteScopeParams{Node: ref.Node, Kind: ref.Kind, OverRef: ref.Over}); err != nil {
			return protocol.Scope{}, err
		}
	} else {
		if old != nil && old.Note == want.Note {
			return *old, nil
		}
		want.SetBy, want.SetAt = actor, now
		if err := q.PutScope(context.Background(), dborg.PutScopeParams{
			Node: want.Node, Kind: want.Kind, OverRef: want.Over,
			Note: want.Note, SetBy: actor, SetAt: now,
		}); err != nil {
			return protocol.Scope{}, err
		}
	}
	return *ref, nil
}

// NodeScopes returns the scopes of one node.
func (s *Store) NodeScopes(node string) ([]protocol.Scope, error) {
	rows, err := s.q().NodeScopes(context.Background(), node)
	if err != nil {
		return nil, err
	}
	return scopeRows(rows), nil
}

// AllScopes returns the scopes of every node.
func (s *Store) AllScopes() ([]protocol.Scope, error) {
	rows, err := s.q().AllScopes(context.Background())
	if err != nil {
		return nil, err
	}
	return scopeRows(rows), nil
}

func scopeRows(rows []dborg.NodeScope) []protocol.Scope {
	out := []protocol.Scope{}
	for _, row := range rows {
		out = append(out, protocol.Scope{Node: row.Node, Kind: row.Kind, Over: row.OverRef, Note: row.Note, SetBy: row.SetBy, SetAt: row.SetAt})
	}
	return out
}

// ScopesWithRepos returns the scopes of one node and, for each agent scope, the
// repos it covers: the repos the agent owns or leads. The daemon matches a
// folder's repo against them without reading the graph. One indexed query for
// the scopes, and one more per agent scope, which is rare.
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
		var list []string
		switch kind {
		case "agent":
			rs, err := s.RepoLayout()
			if err != nil {
				return nil, nil, err
			}
			if rs.Unified {
				list, err = s.q().RepoLedByAgent(context.Background(), id)
			} else {
				list, err = dborg.ReposOwnedOrLedLegacy(s.db, id, rs.ExplicitLeads())
			}
			if err != nil {
				return nil, nil, err
			}
		default:
			continue
		}
		repos[sc.Over] = list
	}
	return scopes, repos, nil
}
