package org

import (
	"context"
	"strings"

	dborg "github.com/niparis/agent-net/internal/db/org"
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
// level. Keep it equal to the queries in this file (see readRecorded).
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
	values, err := r.scopeValues("repo", repo)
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
	values, err := r.scopeValues("agent", agent)
	if err != nil {
		return nil, err
	}
	r.agentValues[agent] = values
	return values, nil
}

func (r *charterResolver) scopeValues(level, scope string) ([]charterValue, error) {
	rows, err := r.store.q().CharterValuesByScope(context.Background(), dborg.CharterValuesByScopeParams{Level: level, Scope: scope})
	if err != nil {
		return nil, err
	}
	values := make([]charterValue, 0, len(rows))
	for _, row := range rows {
		values = append(values, charterValue{attr: row.Attr, value: row.Value})
	}
	return values, nil
}

// preloadRepos reads the given Repos' charters in one query.
func (r *charterResolver) preloadRepos(repos []string) error {
	repos = uniqueNonEmpty(repos)
	rows, err := r.store.q().CharterValuesInScopes(context.Background(), dborg.CharterValuesInScopesParams{Level: "repo", Scopes: repos})
	if err != nil {
		return err
	}
	for _, row := range rows {
		r.repoValues[row.Scope] = append(r.repoValues[row.Scope], charterValue{attr: row.Attr, value: row.Value})
	}
	r.repoValuesReady = true
	return nil
}

// preloadAgents reads the given Agents' charters in one query.
func (r *charterResolver) preloadAgents(agents []string) error {
	agents = uniqueNonEmpty(agents)
	rows, err := r.store.q().CharterValuesInScopes(context.Background(), dborg.CharterValuesInScopesParams{Level: "agent", Scopes: agents})
	if err != nil {
		return err
	}
	for _, row := range rows {
		r.agentValues[row.Scope] = append(r.agentValues[row.Scope], charterValue{attr: row.Attr, value: row.Value})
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
