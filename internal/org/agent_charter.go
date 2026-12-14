package org

import (
	"encoding/json"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// ShortAgentChartersTables are the tables ApplyAgentChartersWith reads for a
// short view, which is the one the agent list uses: the node charters and the
// charter levels (CharterTables). A long view also reads the graph and the
// settings snapshot. Keep it equal to the queries there and in the resolver
// (see readThrough).
var ShortAgentChartersTables = TableUnion(CharterTables)

// ApplyAgentCharters adds only the public charter fields to agent views.
func (s *Store) ApplyAgentCharters(agents []protocol.AgentView, short bool) error {
	var in agentViewInputs
	if !short {
		var err error
		if in, err = s.agentViewInputs(); err != nil {
			return err
		}
	}
	return s.applyAgentChartersWith(agents, short, in)
}

// ApplyAgentChartersWith is ApplyAgentCharters with the graph and snapshot the
// caller already read.
func (s *Store) ApplyAgentChartersWith(agents []protocol.AgentView, short bool, graph protocol.Graph, snap settings.Snapshot) error {
	return s.applyAgentChartersWith(agents, short, agentViewInputs{graph: graph, snap: snap})
}

// applyAgentChartersWith takes the graph and snapshot the caller already read.
// A short view does not use them.
func (s *Store) applyAgentChartersWith(agents []protocol.AgentView, short bool, in agentViewInputs) error {
	rows, err := s.db.Query(`SELECT scope,attr,value FROM charter_values WHERE level='repo' AND attr IN ('purpose','maturity','accepts','refuses','feature_requests')`)
	if err != nil {
		return err
	}
	defer rows.Close()
	byNode := map[string]protocol.AgentCharter{}
	for rows.Next() {
		var node, attr, value string
		if err := rows.Scan(&node, &attr, &value); err != nil {
			return err
		}
		c := byNode[node]
		switch attr {
		case "purpose":
			c.Purpose = value
		case "maturity":
			c.Maturity = value
		case "accepts":
			c.Accepts = value
		case "refuses":
			c.Refuses = value
		case "feature_requests":
			c.FeatureRequests = value
		}
		byNode[node] = c
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	settingsByNode := map[string]map[string]string{}
	if !short {
		snap := in.snap
		for _, v := range snap.Values {
			if v.Level != "repo" || v.Item != "" {
				continue
			}
			for old, key := range deliveryNodeKeys {
				if v.Key != key {
					continue
				}
				var value string
				if json.Unmarshal(v.Value, &value) != nil || protocol.ValidateNodeSetting(old, value) != nil {
					continue
				}
				if settingsByNode[v.Scope] == nil {
					settingsByNode[v.Scope] = map[string]string{}
				}
				settingsByNode[v.Scope][old] = value
			}
		}
		for _, a := range agents {
			project := ProjectOfSession(a)
			charted := ChartedProject(in.graph, project)
			if charted == "" {
				settingsByNode[project] = NodeEffectiveSettings(snap, "", "", nil)
			} else {
				settingsByNode[project] = NodeEffectiveSettings(snap, charted, byNode[charted].Maturity, settingsByNode[charted])
			}
		}
	}
	cut := func(s string) string {
		r := []rune(s)
		if short && len(r) > 300 {
			return string(r[:300])
		}
		return s
	}
	// Resolve every row's charter from one in-memory set of level values. The
	// Agents path runs every second, so it must not run per-row queries.
	charters := s.newCharterResolver()
	repos := make([]string, 0, len(agents))
	ids := make([]string, 0, len(agents))
	for _, a := range agents {
		repos = append(repos, ProjectOfSession(a))
		ids = append(ids, a.AgentID)
	}
	if err := charters.preloadRepos(repos); err != nil {
		return err
	}
	if err := charters.preloadAgents(ids); err != nil {
		return err
	}
	for i := range agents {
		a := &agents[i]
		project := ProjectOfSession(*a)
		c := byNode[project]
		effective, err := charters.resolve(project, a.AgentID)
		if err != nil {
			return err
		}
		c.Purpose, c.Maturity, c.Accepts, c.Refuses, c.FeatureRequests = effective.Purpose, effective.Maturity, effective.Accepts, effective.Refuses, effective.FeatureRequests
		c.Effective = &effective
		if c.Purpose == "" && a.Repo.Description != "" {
			c.Purpose = a.Repo.Description
			c.PurposeFallback = true
		}
		c.Purpose = cut(c.Purpose)
		c.Maturity = cut(c.Maturity)
		c.Accepts = cut(c.Accepts)
		c.Refuses = cut(c.Refuses)
		c.FeatureRequests = cut(c.FeatureRequests)
		if !short {
			// A single agent's view carries its node's rules, so a session can
			// check its own rules. A list stays compact.
			c.Rules = protocol.RulesFor(c.Maturity, settingsByNode[project])
			if c.Rules == nil {
				c.Rules = []protocol.PublicRule{}
			}
		}
		a.Charter = c
	}
	return nil
}
