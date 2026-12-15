package org

import (
	"database/sql"
	"strings"

	"github.com/niparis/agent-net/internal/protocol"
)

// charterValue is one stored level contribution, in query order.
type charterValue struct {
	attr  string
	value string
}

// charterResolver applies the Repo -> Agent precedence from
// values held in memory. A single read loads only what one row needs; a list
// preloads the same maps once for every row. Both paths call resolve, so the
// precedence and the refuses union live in one place.
type charterResolver struct {
	store *Store

	repoValues      map[string][]charterValue
	repoValuesReady bool

	agentValues      map[string][]charterValue
	agentValuesReady bool
}

// CharterTables are the tables the resolver reads: the charter values of each
// level. Keep it equal to the queries in this file (see readThrough).
var CharterTables = []string{"charter_values"}

func (s *Store) newCharterResolver() *charterResolver {
	return &charterResolver{
		store:       s,
		repoValues:  map[string][]charterValue{},
		agentValues: map[string][]charterValue{},
	}
}

func (r *charterResolver) repoCharter(repo string) ([]charterValue, error) {
	if values, ok := r.repoValues[repo]; ok {
		return values, nil
	}
	if r.repoValuesReady {
		return nil, nil
	}
	values, err := r.scanValues(`SELECT attr,value FROM charter_values WHERE level='repo' AND scope=? ORDER BY attr`, repo)
	if err != nil {
		return nil, err
	}
	r.repoValues[repo] = values
	return values, nil
}

func (r *charterResolver) agentCharter(agent string) ([]charterValue, error) {
	if values, ok := r.agentValues[agent]; ok {
		return values, nil
	}
	if r.agentValuesReady {
		return nil, nil
	}
	values, err := r.scanValues(`SELECT attr,value FROM charter_values WHERE level='agent' AND scope=? ORDER BY attr`, agent)
	if err != nil {
		return nil, err
	}
	r.agentValues[agent] = values
	return values, nil
}

func (r *charterResolver) scanValues(query string, args ...any) ([]charterValue, error) {
	rows, err := r.store.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var values []charterValue
	for rows.Next() {
		var v charterValue
		if err := rows.Scan(&v.attr, &v.value); err != nil {
			return nil, err
		}
		values = append(values, v)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return values, nil
}

// preloadRepos reads the given Repos' charters in one query.
func (r *charterResolver) preloadRepos(repos []string) error {
	repos = uniqueNonEmpty(repos)
	rows, err := queryIn(r.store.db, `SELECT scope,attr,value FROM charter_values WHERE level='repo' AND scope IN (%s) ORDER BY scope,attr`, repos)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var node string
		var v charterValue
		if err := rows.Scan(&node, &v.attr, &v.value); err != nil {
			return err
		}
		r.repoValues[node] = append(r.repoValues[node], v)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	r.repoValuesReady = true
	return nil
}

// preloadAgents reads the given Agents' charters in one query.
func (r *charterResolver) preloadAgents(agents []string) error {
	agents = uniqueNonEmpty(agents)
	rows, err := queryIn(r.store.db, `SELECT scope,attr,value FROM charter_values WHERE level='agent' AND scope IN (%s) ORDER BY scope,attr`, agents)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var v charterValue
		if err := rows.Scan(&id, &v.attr, &v.value); err != nil {
			return err
		}
		r.agentValues[id] = append(r.agentValues[id], v)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	r.agentValuesReady = true
	return nil
}

func uniqueNonEmpty(values []string) []string {
	seen := make(map[string]bool, len(values))
	out := values[:0]
	for _, v := range values {
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

func queryIn(db interface {
	Query(query string, args ...any) (*sql.Rows, error)
}, format string, values []string) (*sql.Rows, error) {
	if len(values) == 0 {
		// No row names the level: read nothing without a round trip.
		return db.Query(`SELECT NULL,NULL,NULL WHERE 0`)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(values)), ",")
	args := make([]any, len(values))
	for i, v := range values {
		args[i] = v
	}
	return db.Query(strings.Replace(format, "%s", placeholders, 1), args...)
}

// flattenCharterValues joins a scope's stored rows into one plain-text purpose.
// Legacy accepts, refuses and rules rows stay readable with labeled prefixes
// until the scope's purpose is rewritten.
func flattenCharterValues(values []charterValue) string {
	var purpose, accepts, refuses, rules string
	for _, v := range values {
		if v.value == "" {
			continue
		}
		switch v.attr {
		case "purpose":
			purpose = v.value
		case "accepts":
			accepts = v.value
		case "refuses":
			refuses = v.value
		case "rules":
			rules = v.value
		}
	}
	var parts []string
	if purpose != "" {
		parts = append(parts, purpose)
	}
	if accepts != "" {
		parts = append(parts, "Accepts: "+accepts)
	}
	if refuses != "" {
		parts = append(parts, "Refuses: "+refuses)
	}
	if rules != "" {
		parts = append(parts, "Rules: "+rules)
	}
	return strings.Join(parts, "\n")
}

// resolve applies the stored levels to one Repo and Agent context.
func (r *charterResolver) resolve(repo, agent string) (protocol.Charter, error) {
	var c protocol.Charter
	var parts []string
	if repo != "" {
		values, err := r.repoCharter(repo)
		if err != nil {
			return c, err
		}
		if text := flattenCharterValues(values); text != "" {
			parts = append(parts, text)
		}
	}
	if agent != "" {
		values, err := r.agentCharter(agent)
		if err != nil {
			return c, err
		}
		if text := flattenCharterValues(values); text != "" {
			parts = append(parts, text)
		}
	}
	c.Purpose = strings.Join(parts, "\n")
	return c, nil
}
