package org

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	delegated "github.com/niparis/agent-net/internal/authority"
	dborg "github.com/niparis/agent-net/internal/db/org"
	"github.com/niparis/agent-net/internal/protocol"
)

// GraphLifecycle creates a typed identity or deactivates it without deleting data.
// Validation uses the same transaction as a write, but rolls it back.
func (s *Store) GraphLifecycle(action string, p protocol.GraphLifecycleRequest, actor string, validate bool) error {
	if err := s.RequireGraphRefs(); err != nil {
		return err
	}
	if !ActorAllowed(actor, "rule") {
		return reject("only the owner may change repo or agent lifecycle")
	}
	kind, verb, ok := strings.Cut(action, ".")
	if !ok || (kind != "repo" && kind != "agent") {
		return reject("invalid lifecycle action")
	}
	if actor == "cto" && delegated.RefusedForCTO(action) {
		return reject("owner approval required")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now().UnixNano()
	var id string
	if verb == "create" {
		if !ValidGraphName(p.Name) {
			return reject("invalid %s name", kind)
		}
		if kind == "repo" && p.Role != "" {
			return reject("role belongs to an agent")
		}
		if p.Role == "bot" {
			return reject("the role bot belongs to connected apps")
		}
		if len(p.Role) > protocol.CharterValueMaxBytes || strings.IndexFunc(p.Role, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
			return reject("invalid agent role")
		}
		id = p.Name
		exists, err := dborg.DisplayNameTaken(tx, kind, id, p.Name)
		if err != nil {
			return err
		}
		if exists {
			return reject("%s name or identity already exists: %q", kind, p.Name)
		}
		if kind == "repo" {
			err = dborg.New(tx).CreateRepo(context.Background(), dborg.CreateRepoParams{ID: id, DisplayName: p.Name, CreatedAt: now, UpdatedAt: now})
		} else {
			err = dborg.New(tx).CreateAgent(context.Background(), dborg.CreateAgentParams{ID: id, DisplayName: p.Name, Role: p.Role, CreatedAt: now, UpdatedAt: now})
		}
		if err != nil {
			return err
		}
	} else {
		if (kind == "repo" && verb != "archive") || (kind == "agent" && verb != "tombstone") || p.Ref == nil || p.Ref.Kind != kind {
			return reject("%s requires a typed %s ref", verb, kind)
		}
		if err = p.Ref.Validate(); err != nil {
			return err
		}
		id = p.Ref.ID
		err = setLifecycleTx(tx, kind, id, "active", "inactive", actor, now)
	}
	if err != nil {
		return err
	}
	if validate {
		return nil
	}
	return tx.Commit()
}

// setLifecycleTx checks current references before deactivation.
func setLifecycleTx(tx *sql.Tx, kind, id, expected, next, actor string, now int64) error {
	if !ActorAllowed(actor, "rule") {
		return reject("only the owner may change repo or agent lifecycle")
	}
	var inactive bool
	var err error
	q := dborg.New(tx)
	switch kind {
	case "repo":
		inactive, err = q.RepoArchived(context.Background(), id)
	case "agent":
		inactive, err = q.AgentTombstoned(context.Background(), id)
	default:
		return reject("invalid lifecycle kind")
	}
	if err == sql.ErrNoRows {
		return reject("unknown %s %q", kind, id)
	}
	if err != nil {
		return err
	}
	current := "active"
	if inactive {
		current = "inactive"
	}
	if current != expected || (next != "active" && next != "inactive") || next == current {
		return reject("%s state changed before this operation", kind)
	}
	if kind == "agent" && next == "inactive" {
		bot, err := q.AgentIsBot(context.Background(), id)
		if err != nil {
			return err
		}
		if bot {
			return reject("a bot node is archived when its app is revoked")
		}
	}
	if next == "inactive" {
		refs, err := lifecycleReferences(tx, kind, id)
		if err != nil {
			return err
		}
		if len(refs) > 0 {
			return reject("cannot deactivate %s %q; still referenced by: %s", kind, id, strings.Join(refs, "; "))
		}
	}
	if kind == "repo" {
		if next == "inactive" {
			err = q.ArchiveRepo(context.Background(), id)
		} else {
			err = q.UnarchiveRepo(context.Background(), id)
		}
	} else {
		err = q.SetAgentTombstone(context.Background(), dborg.SetAgentTombstoneParams{Tombstone: int64(BoolInt(next == "inactive")), UpdatedAt: now, ID: id})
	}
	if err != nil {
		return err
	}
	return nil
}

// Only active references block deactivation. Charters, settings and historical
// sessions/runs/changes stay attached, as does an archived repo's owner.
func lifecycleReferences(tx *sql.Tx, kind, id string) ([]string, error) {
	q := dborg.New(tx)
	var refs []string
	add := func(label string, rows []string, err error) error {
		if err != nil {
			return err
		}
		for _, v := range rows {
			refs = append(refs, fmt.Sprintf("%s %s", label, v))
		}
		return nil
	}
	edges, err := q.LifecycleEdgeRefs(context.Background(), dborg.LifecycleEdgeRefsParams{Kind: kind, ID: id})
	if err = add("edge", edges, err); err != nil {
		return nil, err
	}
	if kind == "repo" {
		sessions, err := q.LifecycleRepoSessionRefs(context.Background(), id)
		if err = add("session", sessions, err); err != nil {
			return nil, err
		}
		checkouts, err := q.LifecycleRepoCheckoutRefs(context.Background(), id)
		if err = add("checkout", checkouts, err); err != nil {
			return nil, err
		}
		changes, err := q.LifecycleRepoChangeRefs(context.Background(), id)
		if err = add("delivery change", changes, err); err != nil {
			return nil, err
		}
		mergers, err := q.LifecycleRepoMergerRefs(context.Background(), id)
		if err = add("merger", mergers, err); err != nil {
			return nil, err
		}
		workers, err := q.LifecycleRepoWorkerRefs(context.Background(), id)
		if err = add("worker start", workers, err); err != nil {
			return nil, err
		}
		return refs, nil
	}
	if id == "cto" {
		return []string{"the CTO identity"}, nil
	}
	leads, err := q.LifecycleRepoLeadRefs(context.Background(), id)
	if err = add("repo lead", leads, err); err != nil {
		return nil, err
	}
	sessions, err := q.LifecycleAgentSessionRefs(context.Background(), id)
	if err = add("session", sessions, err); err != nil {
		return nil, err
	}
	tasks, err := q.LifecycleAgentTaskRefs(context.Background(), id)
	if err = add("delivery task", tasks, err); err != nil {
		return nil, err
	}
	workers, err := q.LifecycleAgentWorkerRefs(context.Background(), id)
	if err = add("worker start", workers, err); err != nil {
		return nil, err
	}
	return refs, nil
}

// Legacy edge writes must not reattach an inactive identity.
func liveEdgeEndpoints(tx *sql.Tx, e protocol.Edge) error {
	from, to := e.EndpointKinds()
	for _, r := range []struct{ kind, id string }{{from, e.From}, {to, e.To}} {
		if r.kind == "special" || r.id == "*" {
			continue
		}
		if r.kind == "agent" && r.id == protocol.CTONodeName {
			r.id = "cto"
		}
		found, err := dborg.EndpointLive(tx, r.kind, r.id)
		if err != nil {
			return err
		}
		if !found {
			return reject("unknown or inactive %s endpoint %q", r.kind, r.id)
		}
	}
	return nil
}
