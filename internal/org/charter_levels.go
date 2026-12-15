package org

import (
	"github.com/niparis/agent-net/internal/protocol"
)

// Repo and agent charter levels share charter_values. Repo and Agent history keeps
// its own types (charter, agent_charter). Empty values mean inherit.
func (s *Store) SetLevelCharter(q protocol.CharterSetRequest, actor string, validate bool) error {
	err := s.setLevelCharter(q, actor, validate)
	if validate {
		return err
	}
	return s.charterWrote(err)
}

func (s *Store) setLevelCharter(q protocol.CharterSetRequest, actor string, validate bool) error {
	level, scope := q.Level, q.Node
	if q.Level != "" && !protocol.CharterAttributeAtLevel(q.Level, q.Attr) {
		return reject("attribute %s is not allowed at %s level", q.Attr, q.Level)
	}
	if q.Ref != nil {
		if err := q.Ref.Validate(); err != nil {
			return err
		}
		if level != "" && level != q.Ref.Kind {
			return reject("level does not match ref")
		}
		level, scope = q.Ref.Kind, q.Ref.ID
	}
	if level == "" {
		level = "repo"
	}
	if level == "repo" {
		if q.Ref != nil {
			return s.SetRefCharter(*q.Ref, q.Attr, q.Value, actor, validate)
		}
		if !validate {
			return s.SetCharter(scope, q.Attr, q.Value, actor)
		}
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		return setCharterTx(tx, scope, q.Attr, q.Value, actor, s.now().UnixNano())
	}
	if level == "agent" {
		return s.SetRefCharter(protocol.GraphRef{Kind: "agent", ID: scope}, q.Attr, q.Value, actor, validate)
	}
	return reject("invalid charter level")
}

// EffectiveCharter resolves Repo -> Agent. An Agent may work in
// multiple Repos; the caller supplies its current Repo explicitly.
func (s *Store) EffectiveCharter(repo, agent string) (protocol.Charter, error) {
	return s.newCharterResolver().resolve(repo, agent)
}

func (s *Store) applyEffectiveCharters(g *protocol.Graph) error {
	for i := range g.Nodes {
		n := &g.Nodes[i]
		if n.Active != nil && !*n.Active {
			continue
		}
		repo, agent := "", ""
		if n.Ref != nil {
			switch n.Ref.Kind {
			case "repo":
				repo = n.Ref.ID
			case "agent":
				agent = n.Ref.ID
				// A standalone Agent uses its sole owned Repo when that context is unique.
				if err := s.db.QueryRow(`SELECT CASE WHEN count(*)=1 THEN min(id) ELSE '' END FROM repos WHERE lead_agent_id=? AND archived=0`, agent).Scan(&repo); err != nil {
					return err
				}
			default:
				continue
			}
		} else {
			repo = n.Name
		}
		c, err := s.EffectiveCharter(repo, agent)
		if err != nil {
			return err
		}
		n.Charter = c
	}
	return nil
}
