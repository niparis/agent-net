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
// (see readRecorded).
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
				settingsByNode[project] = NodeEffectiveSettings(snap, "", nil)
			} else {
				settingsByNode[project] = NodeEffectiveSettings(snap, charted, settingsByNode[charted])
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
		var c protocol.AgentCharter
		effective, err := charters.resolve(project, a.AgentID)
		if err != nil {
			return err
		}
		c.Purpose = effective.Purpose
		c.Effective = &effective
		if c.Purpose == "" && a.Repo.Description != "" {
			c.Purpose = a.Repo.Description
			c.PurposeFallback = true
		}
		c.Purpose = cut(c.Purpose)
		if !short {
			// A single agent's view carries its node's rules, so a session can
			// check its own rules. A list stays compact.
			c.Rules = protocol.RulesFor(settingsByNode[project])
			if c.Rules == nil {
				c.Rules = []protocol.PublicRule{}
			}
		}
		a.Charter = c
	}
	return nil
}
